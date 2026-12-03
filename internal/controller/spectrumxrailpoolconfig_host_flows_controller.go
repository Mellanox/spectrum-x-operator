/*
 Copyright 2025, NVIDIA CORPORATION & AFFILIATES

 Licensed under the Apache License, Version 2.0 (the "License");
 you may not use this file except in compliance with the License.
 You may obtain a copy of the License at

     http://www.apache.org/licenses/LICENSE-2.0

 Unless required by applicable law or agreed to in writing, software
 distributed under the License is distributed on an "AS IS" BASIS,
 WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 See the License for the specific language governing permissions and
 limitations under the License.
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"net"

	"github.com/go-logr/logr"

	sriovv1 "github.com/k8snetworkplumbingwg/sriov-network-operator/api/v1"
	"github.com/k8snetworkplumbingwg/sriov-network-operator/pkg/apply"
	sriovhosttypes "github.com/k8snetworkplumbingwg/sriov-network-operator/pkg/host/types"
	"github.com/k8snetworkplumbingwg/sriov-network-operator/pkg/render"
	"k8s.io/apimachinery/pkg/api/equality"
	uns "k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	kscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/Mellanox/spectrum-x-operator/api/v1alpha2"
	"github.com/Mellanox/spectrum-x-operator/internal/ovssafestart"
	"github.com/Mellanox/spectrum-x-operator/pkg/config"
	"github.com/Mellanox/spectrum-x-operator/pkg/exec"
	"github.com/Mellanox/spectrum-x-operator/pkg/state"
)

const (
	hostFlowsCookie    uint64 = 0x2
	xplaneBridge              = "br-xplane"
	railBridgeTemplate        = "br-rail-%s"
)

const SpectrumXRailPoolConfigControllerName = "SpectrumXRailPoolConfigController"

const (
	sriovNodePolicyType     = "SriovNetworkNodePolicy"
	sriovNetworkPoolConfig  = "SriovNetworkPoolConfig"
	sriovOVSNetworkType     = "OVSNetwork"
	ovsDataPathType         = "netdev"
	ovsNetworkInterfaceType = "doca"
	devlinkApplyOnPF        = "PF"
	devlinkCmodeRuntime     = "runtime"
	configValueTrue         = "true"
)

// defaultOvsConfig are the OvsConfig options the operator always sets on the
// generated SriovNetworkPoolConfig. rpc.Spec.OvsConfig is merged on top of this
// map, so user input can only add new keys or override these defaults, never
// remove them.
var defaultOvsConfig = map[string]string{
	"doca-init":          configValueTrue,
	"hw-offload":         configValueTrue,
	"hw-offload-ct-size": "0",
	"max-idle":           "300000",
}

const (
	DaemonSet      = "DaemonSet"
	Role           = "Role"
	RoleBinding    = "RoleBinding"
	ServiceAccount = "ServiceAccount"
)

const (
	finalizerName         = "spectrumx.nvidia.com/spectrumxrailpoolconfig"
	labelOwnerName        = "spectrumx.nvidia.com/owner-name"
	labelRailTopologyName = "spectrumx.nvidia.com/rail-topology-name"
	labelMultiplane       = "spectrumx.nvidia.com/multiplane"
	labelMultiplaneValue  = "true"
	unusedPolicySuffix    = "-unused"
)

const (
	rdmaQoSToS = 96
	rdmaQoSTC  = 96
)

// SpectrumXRailPoolConfigHostFlowsReconciler reconciles a SpectrumXRailPoolConfig object
type SpectrumXRailPoolConfigHostFlowsReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	exec     exec.API
	bridge   sriovhosttypes.BridgeInterface
	nodeName string
	ownPod   types.NamespacedName
	// hostRoot prefixes safe-start install paths in tests; empty in production
	// where /var/lib/spectrum-x and the ovs drop-in dir are bind-mounted.
	hostRoot string
}

func NewSpectrumXRailPoolConfigHostFlowsReconciler(
	client client.Client,
	scheme *runtime.Scheme,
	execAPI exec.API,
	bridge sriovhosttypes.BridgeInterface,
	nodeName string,
) *SpectrumXRailPoolConfigHostFlowsReconciler {
	return &SpectrumXRailPoolConfigHostFlowsReconciler{
		Client:   client,
		Scheme:   scheme,
		exec:     execAPI,
		bridge:   bridge,
		nodeName: nodeName,
	}
}

// +kubebuilder:rbac:groups=spectrumx.nvidia.com,resources=spectrumxrailpoolconfigs,verbs=get;list;watch
// +kubebuilder:rbac:groups=spectrumx.nvidia.com,resources=spectrumxrailpoolconfigs/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=sriovnetwork.openshift.io,resources=sriovnetworknodepolicies,verbs=create;patch;get;list;watch;update;delete
// +kubebuilder:rbac:groups=sriovnetwork.openshift.io,resources=sriovnetworkpoolconfigs,verbs=create;patch;get;list;watch;update;delete
// +kubebuilder:rbac:groups=sriovnetwork.openshift.io,resources=ovsnetworks,verbs=create;patch;get;list;watch;update;delete
// +kubebuilder:rbac:groups=sriovnetwork.openshift.io,resources=sriovnetworknodestates,verbs=get;list;watch
// +kubebuilder:rbac:groups=core,resources=nodes,verbs=get;list;watch
// +kubebuilder:rbac:groups=core,resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=events,verbs=get;create;patch;update
// +kubebuilder:rbac:groups=apps,resources=daemonsets,verbs=get;list;watch;create;update
// +kubebuilder:rbac:groups=nv-ipam.nvidia.com,resources=cidrpools,verbs=get;list;watch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// TODO(user): Modify the Reconcile function to compare the state specified by
// the SpectrumXRailPoolConfig object against the actual cluster state, and then
// perform operations to make the cluster state reflect the state specified by
// the user.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.21.0/pkg/reconcile
func (r *SpectrumXRailPoolConfigHostFlowsReconciler) Reconcile(ctx context.Context, rpc *v1alpha2.SpectrumXRailPoolConfig) (ctrl.Result, error) {
	log.FromContext(ctx).V(1).Info("Reconcile called", "name", rpc.Name, "namespace", rpc.Namespace)
	err := r.doReconcile(ctx, rpc)
	return ctrl.Result{}, err
}

func (r *SpectrumXRailPoolConfigHostFlowsReconciler) doReconcile(ctx context.Context, rpc *v1alpha2.SpectrumXRailPoolConfig) error {
	log := log.FromContext(ctx)
	log.V(1).Info("doReconcile started", "name", rpc.Name, "namespace", rpc.Namespace)

	if !controllerutil.ContainsFinalizer(rpc, finalizerName) {
		log.V(1).Info("adding finalizer", "finalizer", finalizerName)
		patch := client.MergeFrom(rpc.DeepCopy())
		controllerutil.AddFinalizer(rpc, finalizerName)
		return r.Patch(ctx, rpc, patch)
	}

	done, err := r.handleDeletion(ctx, rpc, log)
	if done {
		return err
	}

	localNodeSelected, err := r.localNodeMatchesSelector(ctx, rpc.Spec.NodeSelector)
	if err != nil {
		return err
	}

	if localNodeSelected && !r.localNodeStateSucceededForGeneration(rpc) {
		if err := r.patchSyncStatus(ctx, rpc, v1alpha2.SyncStatusInProgress); err != nil {
			return err
		}
	}

	if len(rpc.Spec.RailTopology) < 1 {
		return r.failReconcile(ctx, rpc, log, fmt.Errorf("expected one or more rail topologies to be specified"), "", localNodeSelected)
	}

	if err := r.applyPoolConfig(ctx, rpc); err != nil {
		return r.failReconcile(ctx, rpc, log, err, "", localNodeSelected)
	}
	if err := r.reconcileRailTopologies(ctx, rpc); err != nil {
		return r.failReconcile(ctx, rpc, log, err, "", localNodeSelected)
	}

	if err := r.deleteRemovedRailTopologies(ctx, rpc); err != nil {
		return r.failReconcile(ctx, rpc, log, err, "failed to delete removed rail topologies", localNodeSelected)
	}

	if err := r.processNodeStatus(ctx, rpc, localNodeSelected); err != nil {
		return r.failReconcile(ctx, rpc, log, err, "failed to update sync status", localNodeSelected)
	}

	log.V(1).Info("doReconcile completed", "name", rpc.Name)
	return nil
}

func (r *SpectrumXRailPoolConfigHostFlowsReconciler) localNodeMatchesSelector(ctx context.Context, nodeSelector map[string]string) (bool, error) {
	node := &v1.Node{}
	if err := r.Get(ctx, types.NamespacedName{Name: r.nodeName}, node); err != nil {
		return false, fmt.Errorf("failed to get local node %s: %w", r.nodeName, err)
	}
	return labels.Set(nodeSelector).AsSelector().Matches(labels.Set(node.Labels)), nil
}

func (r *SpectrumXRailPoolConfigHostFlowsReconciler) localNodeStateSucceededForGeneration(rpc *v1alpha2.SpectrumXRailPoolConfig) bool {
	current, err := state.GetNodeState(rpc.Status.NodeStates, r.nodeName)
	return err == nil &&
		current.State == v1alpha2.SyncStatusSucceeded &&
		current.ObservedGeneration == rpc.Generation
}

// applyPoolConfig generates and patches the SriovNetworkPoolConfig owned by rpc.
func (r *SpectrumXRailPoolConfigHostFlowsReconciler) applyPoolConfig(ctx context.Context, rpc *v1alpha2.SpectrumXRailPoolConfig) error {
	log := log.FromContext(ctx)
	poolConfig := r.generateSRIOVNetworkPoolConfig(ctx, rpc)
	poolConfig.SetGroupVersionKind(sriovv1.GroupVersion.WithKind(sriovNetworkPoolConfig))
	poolConfig.Labels = map[string]string{labelOwnerName: rpc.Name}
	log.V(1).Info("patching SriovNetworkPoolConfig", "name", poolConfig.Name)
	if err := r.Patch(ctx, poolConfig, client.Apply, client.ForceOwnership, client.FieldOwner(SpectrumXRailPoolConfigControllerName)); err != nil {
		return fmt.Errorf("error while patching %s %s: %w", poolConfig.GetObjectKind().GroupVersionKind().String(), client.ObjectKeyFromObject(poolConfig), err)
	}
	return nil
}

// failReconcile patches selected local node status to Failed, logs the failure, and returns the original error.
func (r *SpectrumXRailPoolConfigHostFlowsReconciler) failReconcile(
	ctx context.Context, rpc *v1alpha2.SpectrumXRailPoolConfig, log logr.Logger, err error, msg string, localNodeSelected bool,
) error {
	if localNodeSelected {
		if e := r.patchSyncStatusWithMessage(ctx, rpc, v1alpha2.SyncStatusFailed, statusMessage(msg, err)); e != nil {
			log.Error(e, "failed to patch sync status to Failed")
		}
	}
	if msg != "" {
		log.Error(err, msg)
	}
	return err
}

func statusMessage(msg string, err error) string {
	if msg == "" {
		return err.Error()
	}
	return fmt.Sprintf("%s: %v", msg, err)
}

func (r *SpectrumXRailPoolConfigHostFlowsReconciler) handleDeletion(ctx context.Context, rpc *v1alpha2.SpectrumXRailPoolConfig, log logr.Logger) (bool, error) {
	if !rpc.DeletionTimestamp.IsZero() {
		log.V(1).Info("object is being deleted, cleaning up rail topology resources", "name", rpc.Name)
		for _, rt := range rpc.Spec.RailTopology {
			var err error
			if len(rt.NicSelector.PfNames) > 1 {
				err = r.cleanupXPlaneBridges(ctx, &rt)
			}
			if err == nil {
				err = r.deleteRailTopologyResources(ctx, rpc.Namespace, rt.Name)
			}
			if err != nil {
				log.Error(err, "failed to delete rail topology resources", "rail topology", rt)
				localNodeSelected, selectorErr := r.localNodeMatchesSelector(ctx, rpc.Spec.NodeSelector)
				if selectorErr != nil {
					log.Error(selectorErr, "failed to check local node selector before patching failed deletion status")
				} else if localNodeSelected {
					e := r.patchSyncStatusWithMessage(ctx, rpc, v1alpha2.SyncStatusFailed, statusMessage("failed to delete rail topology resources", err))
					if e != nil {
						return true, e
					}
				}
				return true, err
			}
		}
		poolConfig := &sriovv1.SriovNetworkPoolConfig{ObjectMeta: metav1.ObjectMeta{Name: rpc.Name, Namespace: rpc.Namespace}}
		log.V(1).Info("deleting SriovNetworkPoolConfig", "name", rpc.Name)
		if err := r.Delete(ctx, poolConfig); client.IgnoreNotFound(err) != nil {
			return true, fmt.Errorf("failed to delete SriovNetworkPoolConfig %s/%s: %w", rpc.Namespace, rpc.Name, err)
		}

		log.V(1).Info("removing finalizer", "finalizer", finalizerName)
		patch := client.MergeFrom(rpc.DeepCopy())
		controllerutil.RemoveFinalizer(rpc, finalizerName)
		return true, r.Patch(ctx, rpc, patch)
	}
	return false, nil
}

func (r *SpectrumXRailPoolConfigHostFlowsReconciler) reconcileRailTopologies(ctx context.Context, rpc *v1alpha2.SpectrumXRailPoolConfig) error {
	log := log.FromContext(ctx)
	for _, rt := range rpc.Spec.RailTopology {
		log.V(1).Info("reconciling rail topology", "railTopology", rt.Name)
		err := r.reconcileRailTopology(ctx, rpc, rt)
		if err != nil {
			log.Error(err, "failed to reconcile rail topology", "rail topology", rt)
			return err
		}
	}
	return nil
}

func (r *SpectrumXRailPoolConfigHostFlowsReconciler) reconcileRailTopology(ctx context.Context, rpc *v1alpha2.SpectrumXRailPoolConfig, rt v1alpha2.RailTopology) error {
	log := log.FromContext(ctx)
	log.V(1).Info("reconcileRailTopology started", "railTopology", rt.Name, "pfNames", rt.NicSelector.PfNames)

	spec := &rpc.Spec
	namespace := rpc.Namespace
	if len(rt.NicSelector.PfNames) == 0 {
		return fmt.Errorf("no PF names are specified in rail topology")
	}

	isMultiplane := len(rt.NicSelector.PfNames) > 1
	firstPF := rt.NicSelector.PfNames[0]
	remainingPFs := rt.NicSelector.PfNames[1:]

	ownerLabels := map[string]string{
		labelOwnerName:        rpc.Name,
		labelRailTopologyName: rt.Name,
	}
	if isMultiplane {
		ownerLabels[labelMultiplane] = labelMultiplaneValue
	}

	// Do not override a user-defined policy that happens to have the same name.
	existingPolicy, err := r.getControllerOwnedPolicy(ctx, rt.Name, namespace)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}

	// Primary policy: first PF with numVfs VFs for GPU-to-GPU RDMA traffic.
	log.V(1).Info("generating primary SriovNetworkNodePolicy", "railTopology", rt.Name, "pf", firstPF, "numVfs", spec.NumVfs)
	policy := r.generateSRIOVNetworkNodePolicy(ctx, spec, &rt, rt.Name, rt.Name, []string{firstPF}, spec.NumVfs, isMultiplane, namespace)
	policy.Labels = ownerLabels

	if apierrors.IsNotFound(err) {
		// Create (not apply) so that a policy created by a user after our read fails with AlreadyExists
		// instead of being silently overwritten.
		log.V(1).Info("creating primary SriovNetworkNodePolicy", "name", policy.Name)
		if err := r.Create(ctx, policy, client.FieldOwner(SpectrumXRailPoolConfigControllerName)); err != nil {
			return fmt.Errorf("error while creating %s %s: %w", policy.GetObjectKind().GroupVersionKind().String(), client.ObjectKeyFromObject(policy), err)
		}
	} else {
		// resourceVersion makes the apply fail with a conflict if the policy changed since we checked ownership.
		policy.ResourceVersion = existingPolicy.ResourceVersion
		log.V(1).Info("patching primary SriovNetworkNodePolicy", "name", policy.Name)
		if err := r.Patch(ctx, policy, client.Apply, client.ForceOwnership, client.FieldOwner(SpectrumXRailPoolConfigControllerName)); err != nil {
			return fmt.Errorf("error while patching %s %s: %w", policy.GetObjectKind().GroupVersionKind().String(), client.ObjectKeyFromObject(policy), err)
		}
	}

	// Secondary policy: remaining PFs with 1 VF each; resource name suffixed with -unused so the
	// device plugin does not expose these VFs for workload scheduling.
	// That's a temporary solution until SR-IOV Operator and Device plugin can't support empty resource name
	// to proceed a configuration without exposing resources to users.
	if len(remainingPFs) > 0 {
		// NOTE: unlike the primary policy, no user-ownership check is done here. We assume nobody
		// creates a SriovNetworkNodePolicy with the "-unused" suffix, so it is safe to force-apply.
		log.V(1).Info("generating secondary SriovNetworkNodePolicy for remaining PFs", "railTopology", rt.Name, "pfs", remainingPFs)
		secondaryPolicy := r.generateSRIOVNetworkNodePolicy(ctx, spec, &rt, rt.Name+unusedPolicySuffix, rt.Name+unusedPolicySuffix, remainingPFs, 1, true, namespace)
		secondaryPolicy.Labels = ownerLabels
		log.V(1).Info("patching secondary SriovNetworkNodePolicy", "name", secondaryPolicy.Name)
		if err := r.Patch(ctx, secondaryPolicy, client.Apply, client.ForceOwnership, client.FieldOwner(SpectrumXRailPoolConfigControllerName)); err != nil {
			return fmt.Errorf("error while patching %s %s: %w", secondaryPolicy.GetObjectKind().GroupVersionKind().String(), client.ObjectKeyFromObject(secondaryPolicy), err)
		}
	}

	addBridge := len(rt.NicSelector.PfNames) > 1

	addVRF := false
	if rt.CidrPoolRef != "" {
		isIPv6, err := r.isCidrPoolIPv6(ctx, rt.CidrPoolRef, namespace)
		if err != nil {
			if !apierrors.IsNotFound(err) {
				return fmt.Errorf("failed to check CIDRPool %s for IPv6: %w", rt.CidrPoolRef, err)
			}
			// CIDRPool not found: clear VRF and proceed so unrelated updates are not blocked.
		} else {
			addVRF = isIPv6
		}
	}

	ovsNetwork := r.generateOVSNetwork(ctx, spec, &rt, addBridge, addVRF, namespace)
	ovsNetwork.SetGroupVersionKind(sriovv1.GroupVersion.WithKind(sriovOVSNetworkType))
	ovsNetwork.Labels = ownerLabels
	log.V(1).Info("patching OVSNetwork", "name", ovsNetwork.Name, "addBridge", addBridge)
	if err := r.Patch(ctx, ovsNetwork, client.Apply, client.ForceOwnership, client.FieldOwner(SpectrumXRailPoolConfigControllerName)); err != nil {
		return fmt.Errorf("error while patching %s %s: %w", ovsNetwork.GetObjectKind().GroupVersionKind().String(), client.ObjectKeyFromObject(ovsNetwork), err)
	}

	if len(rt.NicSelector.PfNames) > 1 {
		log.V(1).Info("configuring xplane for rail topology", "railTopology", rt.Name)
		if err := r.configureXPlane(ctx, rpc, spec, &rt, namespace); err != nil {
			return fmt.Errorf("failed to configure xplane for rail topology %s: %w", rt.Name, err)
		}
	}

	log.V(1).Info("reconcileRailTopology completed", "railTopology", rt.Name)
	return nil
}

func (r *SpectrumXRailPoolConfigHostFlowsReconciler) configureXPlane(ctx context.Context, rpc *v1alpha2.SpectrumXRailPoolConfig, spec *v1alpha2.SpectrumXRailPoolConfigSpec, rt *v1alpha2.RailTopology, namespace string) error {
	log := log.FromContext(ctx)
	log.V(1).Info("configureXPlane started", "railTopology", rt.Name, "nodeName", r.nodeName)

	// Install the OVS safe-start hook early so the next ovs-vswitchd start is
	// protected even if we are still waiting on SriovNetworkNodeState/switchdev.
	if err := ovssafestart.EnsureInstalled(r.hostRoot); err != nil {
		return fmt.Errorf("failed to install ovs safe-start hook: %w", err)
	}

	nodeList := &v1.NodeList{}
	if err := r.List(ctx, nodeList, client.MatchingLabels(spec.NodeSelector)); err != nil {
		return fmt.Errorf("failed to list nodes: %w", err)
	}
	log.V(1).Info("listed nodes for xplane configuration", "count", len(nodeList.Items))

	var localNodeState *sriovv1.SriovNetworkNodeState

	for _, node := range nodeList.Items {
		nodeState := &sriovv1.SriovNetworkNodeState{}
		nsn := types.NamespacedName{Name: node.Name, Namespace: namespace}
		if err := r.Get(ctx, nsn, nodeState); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return fmt.Errorf("failed to get SriovNetworkNodeState for node %s: %w", node.Name, err)
		}
		if node.Name == r.nodeName {
			localNodeState = nodeState
		}
	}

	if localNodeState == nil {
		log.V(1).Info("local node is not part of this pool, skipping xplane configuration", "nodeName", r.nodeName)
		return nil
	}

	if !pfsInSwitchdevMode(localNodeState, rt.NicSelector.PfNames) {
		log.Info("waiting for PFs to enter switchdev before creating xplane bridges",
			"railTopology", rt.Name, "pfNames", rt.NicSelector.PfNames)
		return nil
	}

	log.V(1).Info("creating xplane bridges", "railTopology", rt.Name)
	err := r.createXPlaneBridges(ctx, rt, localNodeState)
	if err != nil {
		return fmt.Errorf("failed to create X-Plane bridges: %w", err)
	}
	log.V(1).Info("deploying xplane", "namespace", namespace)
	if err := r.deployXplane(ctx, r.Client, rpc, r.Scheme, namespace, config.FromEnv()); err != nil {
		return fmt.Errorf("failed to deploy xplane: %w", err)
	}

	log.V(1).Info("configureXPlane completed", "railTopology", rt.Name)
	return nil
}

// pfsInSwitchdevMode reports whether every requested PF is present in the
// SriovNetworkNodeState status with eSwitchMode=switchdev.
func pfsInSwitchdevMode(nodeState *sriovv1.SriovNetworkNodeState, pfNames []string) bool {
	if nodeState == nil || len(pfNames) == 0 {
		return false
	}
	byName := make(map[string]sriovv1.InterfaceExt, len(nodeState.Status.Interfaces))
	for i := range nodeState.Status.Interfaces {
		iface := nodeState.Status.Interfaces[i]
		byName[iface.Name] = iface
	}
	for _, name := range pfNames {
		iface, ok := byName[name]
		if !ok {
			return false
		}
		if iface.EswitchMode != sriovv1.ESwithModeSwitchDev {
			return false
		}
	}
	return true
}

func (r *SpectrumXRailPoolConfigHostFlowsReconciler) deployXplane(ctx context.Context, client client.Client, poolConfig *v1alpha2.SpectrumXRailPoolConfig,
	scheme *runtime.Scheme, namespace string, cfg *config.OperatorConfig,
) error {
	logger := log.FromContext(ctx)
	logger.Info("Deploying Xplane Service")
	tolerations, err := r.flowcontrollerTolerations(ctx)
	if err != nil {
		return err
	}
	data := render.MakeRenderData()
	data.Data["Namespace"] = namespace
	data.Data["ImagePullSecrets"] = cfg.ImagePullSecrets
	data.Data["Image"] = fmt.Sprintf("%s/%s:%s", cfg.XPlaneRepository, cfg.XPlaneImage, cfg.XPlaneVersion)

	objs, err := render.RenderDir("manifests/state-xplane", &data)
	if err != nil {
		return fmt.Errorf("failed to render xplane manifests: %w", err)
	}
	// Sync DaemonSets
	for _, obj := range objs {
		err = syncDsObject(ctx, client, scheme, poolConfig, obj, tolerations)
		if err != nil {
			logger.Error(err, "Couldn't sync SR-IoV daemons objects")
			return err
		}
	}
	return nil
}

func syncDsObject(ctx context.Context, client client.Client, scheme *runtime.Scheme,
	rpc *v1alpha2.SpectrumXRailPoolConfig, obj *uns.Unstructured, tolerations []v1.Toleration,
) error {
	logger := log.FromContext(ctx)
	kind := obj.GetKind()
	logger.V(1).Info("Start to sync Objects", "Kind", kind)
	switch kind {
	case ServiceAccount, Role, RoleBinding:
		if err := controllerutil.SetControllerReference(rpc, obj, scheme); err != nil {
			return err
		}
		if err := apply.ApplyObject(ctx, client, obj); err != nil {
			logger.Error(err, "Fail to sync", "Kind", kind)
			return err
		}
	case DaemonSet:
		ds := &appsv1.DaemonSet{}
		err := updateDaemonsetNodeSelector(obj, rpc.Spec.NodeSelector)
		if err != nil {
			logger.Error(err, "Fail to update DaemonSet's node selector")
			return err
		}
		err = scheme.Convert(obj, ds, nil)
		if err != nil {
			logger.Error(err, "Fail to convert to DaemonSet")
			return err
		}
		ds.Spec.Template.Spec.Tolerations = tolerations
		err = syncDaemonSet(ctx, client, scheme, rpc, ds)
		if err != nil {
			logger.Error(err, "Fail to sync DaemonSet", "Namespace", ds.Namespace, "Name", ds.Name)
			return err
		}
	}
	return nil
}

func syncDaemonSet(ctx context.Context, client client.Client, scheme *runtime.Scheme, rpc *v1alpha2.SpectrumXRailPoolConfig, in *appsv1.DaemonSet) error {
	logger := log.FromContext(ctx)
	logger.V(1).Info("Start to sync DaemonSet", "Namespace", in.Namespace, "Name", in.Name)
	var err error

	if err = controllerutil.SetControllerReference(rpc, in, scheme); err != nil {
		return err
	}
	ds := &appsv1.DaemonSet{}
	err = client.Get(ctx, types.NamespacedName{Namespace: in.Namespace, Name: in.Name}, ds)
	if err != nil {
		if apierrors.IsNotFound(err) {
			logger.V(1).Info("Created DaemonSet", in.Namespace, in.Name)
			err = client.Create(ctx, in)
			if err != nil {
				logger.Error(err, "Fail to create Daemonset", "Namespace", in.Namespace, "Name", in.Name)
				return err
			}
		} else {
			logger.Error(err, "Fail to get Daemonset", "Namespace", in.Namespace, "Name", in.Name)
			return err
		}
	} else {
		logger.V(1).Info("DaemonSet already exists, updating")
		// DeepDerivative checks for changes only comparing non-zero fields in the source struct.
		// This skips default values added by the api server.
		// References in https://github.com/kubernetes-sigs/kubebuilder/issues/592#issuecomment-625738183

		// Note(Adrianc): we check Equality of OwnerReference as we changed sriov-device-plugin owner ref
		// from SriovNetworkNodePolicy to SriovOperatorConfig, hence even if there is no change in spec,
		// we need to update the obj's owner reference.

		if equality.Semantic.DeepEqual(in.OwnerReferences, ds.OwnerReferences) &&
			equality.Semantic.DeepEqual(in.Spec.Template.Spec.Tolerations, ds.Spec.Template.Spec.Tolerations) &&
			equality.Semantic.DeepDerivative(in.Spec, ds.Spec) {
			logger.V(1).Info("Daemonset spec did not change, not updating")
			return nil
		}
		in.ResourceVersion = ds.ResourceVersion
		err = client.Update(ctx, in)
		if err != nil {
			logger.Error(err, "Fail to update DaemonSet", "Namespace", in.Namespace, "Name", in.Name)
			return err
		}
	}
	return nil
}

func updateDaemonsetNodeSelector(obj *uns.Unstructured, nodeSelector map[string]string) error {
	if len(nodeSelector) == 0 {
		return nil
	}

	ds := &appsv1.DaemonSet{}
	scheme := kscheme.Scheme
	err := scheme.Convert(obj, ds, nil)
	if err != nil {
		return fmt.Errorf("failed to convert Unstructured [%s] to DaemonSet: %v", obj.GetName(), err)
	}

	ds.Spec.Template.Spec.NodeSelector = nodeSelector

	err = scheme.Convert(ds, obj, nil)
	if err != nil {
		return fmt.Errorf("failed to convert DaemonSet [%s] to Unstructured: %v", obj.GetName(), err)
	}
	return nil
}

func (r *SpectrumXRailPoolConfigHostFlowsReconciler) createXPlaneBridges(ctx context.Context, rt *v1alpha2.RailTopology, nodeState *sriovv1.SriovNetworkNodeState) error {
	log := log.FromContext(ctx)
	log.Info("createXPlaneBridges(): xplane bridges configuration started")
	// Build map of PF name -> interface info from node state
	ifaceByName := make(map[string]*sriovv1.InterfaceExt, len(nodeState.Status.Interfaces))
	for i := range nodeState.Status.Interfaces {
		iface := &nodeState.Status.Interfaces[i]
		ifaceByName[iface.Name] = iface
	}

	if _, err := r.exec.Execute(fmt.Sprintf(
		"ovs-vsctl --may-exist add-br %s -- set bridge %s datapath_type=%s fail-mode=secure"+
			" -- br-set-external-id %s bridge-id %s",
		xplaneBridge, xplaneBridge, ovsDataPathType, xplaneBridge, xplaneBridge,
	)); err != nil {
		return fmt.Errorf("failed to create bridge %s: %w", xplaneBridge, err)
	}

	// Build desired bridge configs — one bridge per NIC
	// Use ConfigureBridges from sriov-network-operator to manage them via OVSDB.
	brName := fmt.Sprintf(railBridgeTemplate, rt.Name)
	log.Info("createXPlaneBridges(): creating rail bridge", "bridge", brName)
	if _, err := r.exec.Execute(fmt.Sprintf(
		"ovs-vsctl --may-exist add-br %s -- set bridge %s datapath_type=%s fail-mode=standalone"+
			" -- br-set-external-id %s bridge-id %s",
		brName, brName, ovsDataPathType, brName, brName,
	)); err != nil {
		return fmt.Errorf("failed to create bridge %s: %w", brName, err)
	}

	// Create br-xplane bridge. It connects all bridges via patch ports and
	// has no single physical uplink, so it cannot be created via ConfigureBridges.

	numPFs := len(rt.NicSelector.PfNames)
	for idx, pfName := range rt.NicSelector.PfNames {
		planeID := numPFs*rt.SwPlane + idx
		log.Info("createXPlaneBridges(): creating port", "bridge", xplaneBridge, "PF", pfName, "Rail Topology", rt.Name, "planeID", planeID)
		if _, err := r.exec.Execute(fmt.Sprintf(
			"ovs-vsctl --may-exist add-port %s %s"+
				" -- set Interface %s"+
				" mtu_request=%d"+
				" type=doca"+
				" external_ids:xplane-plane-id=%d"+
				" external_ids:xplane-group-id=%s"+
				" external_ids:xplane-uplink=true",
			xplaneBridge, pfName, pfName, rt.MTU, planeID, rt.Name,
		)); err != nil {
			log.Error(err, "failed to add uplink patch port to bridge", "PF name", pfName, "bridge name", xplaneBridge)
			if errors.Is(err, exec.ErrTimeout) {
				return fmt.Errorf("failed to add port %s to bridge %s: %w", pfName, xplaneBridge, err)
			}
			continue
		}
	}

	patchXplanePort := fmt.Sprintf("patch-xplane-to-%s", brName)
	patchRailPort := fmt.Sprintf("patch-%s-to-xplane", brName)
	if _, err := r.exec.Execute(fmt.Sprintf(
		"ovs-vsctl"+
			" --may-exist add-port %s %s"+
			" -- set Interface %s"+
			" type=patch"+
			" options:peer=%s"+
			" mtu_request=%d"+
			" external_ids:xplane-group-id=%s"+
			" external_ids:xplane-downlink=patch"+
			" -- --may-exist add-port %s %s"+
			" -- set Interface %s"+
			" type=patch"+
			" options:peer=%s"+
			" mtu_request=%d",
		xplaneBridge, patchXplanePort, patchXplanePort, patchRailPort, rt.MTU, rt.Name, brName, patchRailPort, patchRailPort, patchXplanePort, rt.MTU,
	)); err != nil {
		log.Error(err, "failed to add patch port to bridge", "PF name", patchXplanePort, "bridge name", xplaneBridge)
		if errors.Is(err, exec.ErrTimeout) {
			return fmt.Errorf("failed to add patch ports for bridge %s: %w", brName, err)
		}
	}

	return nil
}

// cleanupXPlaneBridges tears down host OVS bridges created by createXPlaneBridges.
// deleteXplane controls whether br-xplane itself is deleted (only on the last rail topology).
// Timeouts are returned so callers retry instead of dropping the resources that reference the
// bridges; other failures are only logged.
func (r *SpectrumXRailPoolConfigHostFlowsReconciler) cleanupXPlaneBridges(ctx context.Context, rt *v1alpha2.RailTopology) error {
	log := log.FromContext(ctx)
	log.V(1).Info("cleanupXPlaneBridges started", "railTopology", rt.Name)
	railBridge := fmt.Sprintf(railBridgeTemplate, rt.Name)
	if _, err := r.exec.Execute(fmt.Sprintf(
		"ovs-vsctl --if-exists del-br %s", railBridge,
	)); err != nil {
		log.Error(err, "failed to delete bridge", "bridge name", railBridge)
		if errors.Is(err, exec.ErrTimeout) {
			return fmt.Errorf("failed to delete bridge %s: %w", railBridge, err)
		}
	}
	if _, err := r.exec.Execute(fmt.Sprintf(
		"ovs-vsctl --if-exists del-br %s", xplaneBridge,
	)); err != nil {
		log.Error(err, "failed to delete bridge", "bridge name", xplaneBridge)
		if errors.Is(err, exec.ErrTimeout) {
			return fmt.Errorf("failed to delete bridge %s: %w", xplaneBridge, err)
		}
	}
	return nil
}

func (r *SpectrumXRailPoolConfigHostFlowsReconciler) deleteRailTopologyResources(ctx context.Context, namespace, rtName string) error {
	log := log.FromContext(ctx)
	log.V(1).Info("deleteRailTopologyResources started", "namespace", namespace, "railTopology", rtName)

	// Never delete a same-named policy that is not managed by this controller (user-defined).
	policy, err := r.getControllerOwnedPolicy(ctx, rtName, namespace)
	switch {
	case apierrors.IsNotFound(err):
		// nothing to delete
	case err != nil:
		log.Info("skipping deletion of primary SriovNetworkNodePolicy", "name", rtName, "reason", err.Error())
	default:
		log.V(1).Info("deleting primary SriovNetworkNodePolicy", "name", rtName)
		if err := r.Delete(ctx, policy, client.Preconditions{UID: &policy.UID}); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("failed to delete SriovNetworkNodePolicy %s/%s: %w", namespace, rtName, err)
		}
	}

	secondaryPolicy := &sriovv1.SriovNetworkNodePolicy{ObjectMeta: metav1.ObjectMeta{Name: rtName + unusedPolicySuffix, Namespace: namespace}}
	log.V(1).Info("deleting secondary SriovNetworkNodePolicy", "name", rtName+unusedPolicySuffix)
	if err := r.Delete(ctx, secondaryPolicy); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("failed to delete secondary SriovNetworkNodePolicy %s/%s: %w", namespace, rtName+unusedPolicySuffix, err)
	}

	ovsNetwork := &sriovv1.OVSNetwork{ObjectMeta: metav1.ObjectMeta{Name: rtName, Namespace: namespace}}
	log.V(1).Info("deleting OVSNetwork", "name", rtName)
	if err := r.Delete(ctx, ovsNetwork); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("failed to delete OVSNetwork %s/%s: %w", namespace, rtName, err)
	}

	log.V(1).Info("deleteRailTopologyResources completed", "namespace", namespace, "railTopology", rtName)
	return nil
}

func (r *SpectrumXRailPoolConfigHostFlowsReconciler) deleteRemovedRailTopologies(ctx context.Context, rpc *v1alpha2.SpectrumXRailPoolConfig) error {
	log := log.FromContext(ctx)
	log.V(1).Info("deleteRemovedRailTopologies started", "name", rpc.Name)

	currentTopologies := make(map[string]struct{}, len(rpc.Spec.RailTopology))
	for _, rt := range rpc.Spec.RailTopology {
		currentTopologies[rt.Name] = struct{}{}
	}

	policyList := &sriovv1.SriovNetworkNodePolicyList{}
	if err := r.List(
		ctx, policyList,
		client.InNamespace(rpc.Namespace),
		client.MatchingLabels{labelOwnerName: rpc.Name},
	); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to list SriovNetworkNodePolicies: %w", err)
	}
	log.V(1).Info("listed owned SriovNetworkNodePolicies", "count", len(policyList.Items))

	deletedTopologies := make(map[string]struct{})
	for _, policy := range policyList.Items {
		// Prefer the explicit topology name label; fall back to policy name for old policies without the label.
		rtName := policy.Labels[labelRailTopologyName]
		if rtName == "" {
			rtName = policy.Name
		}

		if _, exists := currentTopologies[rtName]; exists {
			continue
		}
		if _, alreadyDeleted := deletedTopologies[rtName]; alreadyDeleted {
			continue
		}
		deletedTopologies[rtName] = struct{}{}

		log.V(1).Info("deleting removed rail topology", "railTopology", rtName)
		isMultiplane := policy.Labels[labelMultiplane] == labelMultiplaneValue ||
			(policy.Labels[labelRailTopologyName] == "" && len(policy.Spec.NicSelector.PfNames) > 1)
		if isMultiplane {
			if err := r.cleanupXPlaneBridges(ctx, &v1alpha2.RailTopology{Name: rtName}); err != nil {
				return err
			}
		}
		if err := r.deleteRailTopologyResources(ctx, rpc.Namespace, rtName); err != nil {
			return err
		}
	}

	log.V(1).Info("deleteRemovedRailTopologies completed", "name", rpc.Name)
	return nil
}

func (r *SpectrumXRailPoolConfigHostFlowsReconciler) processNodeStatus(ctx context.Context, rpc *v1alpha2.SpectrumXRailPoolConfig, localNodeSelected bool) error {
	log := log.FromContext(ctx)
	log.V(1).Info("processNodeStatus started", "name", rpc.Name)

	if !localNodeSelected {
		log.V(1).Info("local node is not part of this pool, skipping node status update", "node", r.nodeName)
		return nil
	}

	nodeState := &sriovv1.SriovNetworkNodeState{}
	nsn := types.NamespacedName{Name: r.nodeName, Namespace: rpc.Namespace}
	if err := r.Get(ctx, nsn, nodeState); err != nil {
		if apierrors.IsNotFound(err) {
			log.V(1).Info("local SriovNetworkNodeState not found, staying InProgress", "node", r.nodeName)
			return r.patchSyncStatus(ctx, rpc, v1alpha2.SyncStatusInProgress)
		}
		return fmt.Errorf("failed to get SriovNetworkNodeState for node %s: %w", r.nodeName, err)
	}

	log.V(1).Info("local node sync status", "node", r.nodeName, "syncStatus", nodeState.Status.SyncStatus)
	switch v1alpha2.State(nodeState.Status.SyncStatus) {
	case v1alpha2.SyncStatusSucceeded:
		if len(nodeState.Spec.Interfaces) == 0 {
			log.V(1).Info("SriovNetworkNodeState succeeded but has no configured interfaces, staying InProgress", "node", r.nodeName)
			return r.patchSyncStatus(ctx, rpc, v1alpha2.SyncStatusInProgress)
		}
		return r.patchSyncStatus(ctx, rpc, v1alpha2.SyncStatusSucceeded)
	case v1alpha2.SyncStatusFailed:
		return r.patchSyncStatus(ctx, rpc, v1alpha2.SyncStatusFailed)
	default:
		return r.patchSyncStatus(ctx, rpc, v1alpha2.SyncStatusInProgress)
	}
}

func (r *SpectrumXRailPoolConfigHostFlowsReconciler) patchSyncStatus(ctx context.Context, rpc *v1alpha2.SpectrumXRailPoolConfig, newState v1alpha2.State) error {
	return r.patchSyncStatusWithMessage(ctx, rpc, newState, "")
}

func (r *SpectrumXRailPoolConfigHostFlowsReconciler) patchSyncStatusWithMessage(ctx context.Context, rpc *v1alpha2.SpectrumXRailPoolConfig, newState v1alpha2.State, message string) error {
	log := log.FromContext(ctx)
	reconcileGeneration := rpc.Generation

	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest := &v1alpha2.SpectrumXRailPoolConfig{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: rpc.Namespace, Name: rpc.Name}, latest); err != nil {
			return err
		}
		if latest.Generation != reconcileGeneration {
			return apierrors.NewConflict(
				schema.GroupResource{Group: v1alpha2.GroupVersion.Group, Resource: "spectrumxrailpoolconfigs"},
				rpc.Name,
				fmt.Errorf("latest generation %d differs from reconcile generation %d", latest.Generation, reconcileGeneration),
			)
		}

		updated := latest.DeepCopy()
		current, nodeStateErr := state.GetNodeState(updated.Status.NodeStates, r.nodeName)
		aggregateStatus, err := r.aggregateSyncStatus(ctx, updated)
		if err != nil {
			return err
		}
		if nodeStateErr == nil &&
			current.State == newState &&
			current.Message == message &&
			current.ObservedGeneration == reconcileGeneration &&
			updated.Status.SyncStatus == aggregateStatus &&
			updated.Status.ObservedGeneration == reconcileGeneration {
			log.V(1).Info("node state unchanged, skipping patch", "name", updated.Name, "node", r.nodeName)
			rpc.Status = updated.Status
			return nil
		}

		log.V(1).Info("patchSyncStatus called", "name", updated.Name, "node", r.nodeName, "newState", newState, "observedGeneration", updated.Status.ObservedGeneration, "generation", updated.Generation)
		if current != nil {
			current.State = newState
			current.Message = message
			current.ObservedGeneration = reconcileGeneration
		} else {
			updated.Status.NodeStates = append(updated.Status.NodeStates, v1alpha2.NodeState{
				Name:               r.nodeName,
				State:              newState,
				Message:            message,
				ObservedGeneration: reconcileGeneration,
			})
		}

		aggregateStatus, err = r.aggregateSyncStatus(ctx, updated)
		if err != nil {
			return err
		}
		updated.Status.SyncStatus = aggregateStatus
		updated.Status.ObservedGeneration = reconcileGeneration

		patch := client.MergeFromWithOptions(latest.DeepCopy(), client.MergeFromWithOptimisticLock{})
		if err := r.Status().Patch(ctx, updated, patch); err != nil {
			return err
		}
		rpc.Status = updated.Status
		return nil
	})
}

func (r *SpectrumXRailPoolConfigHostFlowsReconciler) aggregateSyncStatus(ctx context.Context, rpc *v1alpha2.SpectrumXRailPoolConfig) (v1alpha2.State, error) {
	nodeList := &v1.NodeList{}
	if err := r.List(ctx, nodeList, client.MatchingLabels(rpc.Spec.NodeSelector)); err != nil {
		return "", fmt.Errorf("failed to list nodes for sync status aggregation: %w", err)
	}

	if len(nodeList.Items) == 0 {
		return v1alpha2.SyncStatusInProgress, nil
	}

	statesByNodeName := make(map[string]v1alpha2.NodeState, len(rpc.Status.NodeStates))
	for _, nodeState := range rpc.Status.NodeStates {
		statesByNodeName[nodeState.Name] = nodeState
	}

	allSucceeded := true
	for _, node := range nodeList.Items {
		nodeState, ok := statesByNodeName[node.Name]
		if !ok || nodeState.ObservedGeneration != rpc.Generation {
			allSucceeded = false
			continue
		}
		switch nodeState.State {
		case v1alpha2.SyncStatusFailed:
			return v1alpha2.SyncStatusFailed, nil
		case v1alpha2.SyncStatusSucceeded:
		default:
			allSucceeded = false
		}
	}

	if allSucceeded {
		return v1alpha2.SyncStatusSucceeded, nil
	}
	return v1alpha2.SyncStatusInProgress, nil
}

func (r *SpectrumXRailPoolConfigHostFlowsReconciler) generateSRIOVNetworkPoolConfig(ctx context.Context, rpc *v1alpha2.SpectrumXRailPoolConfig) *sriovv1.SriovNetworkPoolConfig {
	nodeSelector := &metav1.LabelSelector{
		MatchLabels: rpc.Spec.NodeSelector,
	}

	// Start from defaultOvsConfig, then let rpc.Spec.OvsConfig add new keys or
	// override these defaults; user input can never remove a default key.
	ovsConfig := make(map[string]string, len(defaultOvsConfig)+len(rpc.Spec.OvsConfig))
	for k, v := range defaultOvsConfig {
		ovsConfig[k] = v
	}
	for k, v := range rpc.Spec.OvsConfig {
		ovsConfig[k] = v
	}

	nodePool := &sriovv1.SriovNetworkPoolConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      rpc.Name,
			Namespace: rpc.Namespace,
		},
		Spec: sriovv1.SriovNetworkPoolConfigSpec{
			NodeSelector:   nodeSelector,
			RdmaMode:       "exclusive",
			MaxUnavailable: rpc.Spec.MaxUnavailable,
			OvsHardwareOffloadConfig: sriovv1.OvsHardwareOffloadConfig{
				Name:      "",
				OvsConfig: ovsConfig,
			},
		},
	}

	log.FromContext(ctx).V(1).Info("generated SriovNetworkPoolConfig", "object", nodePool)
	return nodePool
}

// getControllerOwnedPolicy returns the SriovNetworkNodePolicy with the given name.
// If the policy does not exist, the returned error satisfies apierrors.IsNotFound.
// It returns another error if the policy exists but is not managed by SpectrumXRailPoolConfigControllerName.
func (r *SpectrumXRailPoolConfigHostFlowsReconciler) getControllerOwnedPolicy(ctx context.Context, name, namespace string) (*sriovv1.SriovNetworkNodePolicy, error) {
	existing := &sriovv1.SriovNetworkNodePolicy{}
	if err := r.Get(ctx, client.ObjectKey{Name: name, Namespace: namespace}, existing); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, err
		}
		return nil, fmt.Errorf("failed to get SriovNetworkNodePolicy %s/%s: %w", namespace, name, err)
	}
	for _, mf := range existing.GetManagedFields() {
		if mf.Manager == SpectrumXRailPoolConfigControllerName {
			return existing, nil
		}
	}
	return nil, fmt.Errorf("SriovNetworkNodePolicy %s/%s already exists and is not owned by %s; refusing to override user-defined policy",
		namespace, name, SpectrumXRailPoolConfigControllerName)
}

func (r *SpectrumXRailPoolConfigHostFlowsReconciler) generateSRIOVNetworkNodePolicy(
	ctx context.Context,
	spec *v1alpha2.SpectrumXRailPoolConfigSpec,
	rt *v1alpha2.RailTopology,
	policyName string,
	resourceName string,
	pfNames []string,
	numVfs int,
	hardwarePLB bool,
	namespace string,
) *sriovv1.SriovNetworkNodePolicy {
	nicSelector := &sriovv1.SriovNetworkNicSelector{
		PfNames: pfNames,
	}

	// Spectrum-X requires hardware-managed flow steering (hmfs) on both SW PLB and HW multiplane.
	// HW multiplane additionally requires multiport e-switch.
	flowSteeringParam := sriovv1.DevlinkParam{
		Name: "flow_steering_mode", Value: "hmfs", Cmode: devlinkCmodeRuntime, ApplyOn: devlinkApplyOnPF,
	}
	eswMultiportParam := sriovv1.DevlinkParam{
		Name: "esw_multiport", Value: configValueTrue, Cmode: devlinkCmodeRuntime, ApplyOn: devlinkApplyOnPF,
	}

	nodePolicy := &sriovv1.SriovNetworkNodePolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      policyName,
			Namespace: namespace,
		},
		Spec: sriovv1.SriovNetworkNodePolicySpec{
			ResourceName: resourceName,
			Mtu:          rt.MTU,
			NumVfs:       numVfs,
			NicSelector:  *nicSelector,
			NodeSelector: spec.NodeSelector,
			IsRdma:       numVfs > 0,
			EswitchMode:  "switchdev",
		},
	}
	if hardwarePLB {
		nodePolicy.Spec.DevlinkParams = sriovv1.DevlinkParams{
			Params: []sriovv1.DevlinkParam{eswMultiportParam, flowSteeringParam},
		}
	} else {
		nodePolicy.Spec.DevlinkParams = sriovv1.DevlinkParams{
			Params: []sriovv1.DevlinkParam{flowSteeringParam},
		}
		// SW PLB: configure OVS bridge on the PF (only when creating VFs).
		if numVfs > 0 {
			nodePolicy.Spec.Bridge = sriovv1.Bridge{
				GroupingPolicy: "perPF",
				OVS: &sriovv1.OVSConfig{
					Bridge: sriovv1.OVSBridgeConfig{
						DatapathType: ovsDataPathType,
					},
					Uplink: sriovv1.OVSUplinkConfig{
						Interface: sriovv1.OVSInterfaceConfig{
							Type:       ovsNetworkInterfaceType,
							MTURequest: &rt.MTU,
						},
					},
				},
			}
		}
	}

	nodePolicy.ManagedFields = nil
	nodePolicy.SetGroupVersionKind(sriovv1.GroupVersion.WithKind(sriovNodePolicyType))
	log.FromContext(ctx).V(1).Info("generated SriovNetworkNodePolicy", "object", nodePolicy)
	return nodePolicy
}

func (r *SpectrumXRailPoolConfigHostFlowsReconciler) cidrPoolToRailConfigs(ctx context.Context, obj client.Object) []reconcile.Request {
	logger := log.FromContext(ctx)
	list := &v1alpha2.SpectrumXRailPoolConfigList{}
	if err := r.List(ctx, list, client.InNamespace(obj.GetNamespace())); err != nil {
		logger.Error(err, "failed to list SpectrumXRailPoolConfigs for CIDRPool", "cidrpool", obj.GetName())
		return nil
	}
	var requests []reconcile.Request
	for _, rpc := range list.Items {
		for _, rt := range rpc.Spec.RailTopology {
			if rt.CidrPoolRef == obj.GetName() {
				requests = append(requests, reconcile.Request{
					NamespacedName: types.NamespacedName{Namespace: rpc.Namespace, Name: rpc.Name},
				})
				break
			}
		}
	}
	return requests
}

func (r *SpectrumXRailPoolConfigHostFlowsReconciler) isCidrPoolIPv6(ctx context.Context, name, namespace string) (bool, error) {
	cidrPool := &uns.Unstructured{}
	cidrPool.SetAPIVersion("nv-ipam.nvidia.com/v1alpha1")
	cidrPool.SetKind("CIDRPool")
	if err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, cidrPool); err != nil {
		return false, fmt.Errorf("failed to get CIDRPool %s/%s: %w", namespace, name, err)
	}
	cidr, found, err := uns.NestedString(cidrPool.Object, "spec", "cidr")
	if err != nil {
		return false, fmt.Errorf("failed to read spec.cidr from CIDRPool %s/%s: %w", namespace, name, err)
	}
	if !found {
		return false, fmt.Errorf("spec.cidr not found in CIDRPool %s/%s", namespace, name)
	}
	ip, _, err := net.ParseCIDR(cidr)
	if err != nil {
		return false, fmt.Errorf("failed to parse CIDR %q from CIDRPool %s/%s: %w", cidr, namespace, name, err)
	}
	return ip.To4() == nil, nil
}

func (r *SpectrumXRailPoolConfigHostFlowsReconciler) generateOVSNetwork(ctx context.Context, spec *v1alpha2.SpectrumXRailPoolConfigSpec, rt *v1alpha2.RailTopology, addBridge bool, addVRF bool, namespace string) *sriovv1.OVSNetwork {
	var ipam string
	switch {
	case rt.IPAM != "":
		ipam = rt.IPAM
	case rt.CidrPoolRef != "":
		ipam = fmt.Sprintf(`{"type": "nv-ipam","poolName": %q, "poolType": "cidrpool"}`, rt.CidrPoolRef)
	}

	rdmDeviceName := fmt.Sprintf("rdma_%s", rt.Name)

	metaPlugins := fmt.Sprintf(`{"type": "rdma", "rdmaQoS": {"tos": %d,"tc": %d}, "args": {"cni": {"rdmaDeviceName": "%s"}}}`, rdmaQoSToS, rdmaQoSTC, rdmDeviceName)
	if addVRF {
		metaPlugins += fmt.Sprintf(`, {"type": "vrf", "vrfname": %q}`, rt.Name)
	}

	ovsNetwork := &sriovv1.OVSNetwork{
		ObjectMeta: metav1.ObjectMeta{
			Name:      rt.Name,
			Namespace: namespace,
		},
		Spec: sriovv1.OVSNetworkSpec{
			ResourceName:      rt.Name,
			InterfaceType:     ovsNetworkInterfaceType,
			NetworkNamespace:  spec.NetworkNamespace,
			MTU:               uint(rt.MTU),
			IPAM:              ipam,
			MetaPluginsConfig: metaPlugins,
		},
	}
	if addBridge {
		ovsNetwork.Spec.Bridge = fmt.Sprintf(railBridgeTemplate, rt.Name)
	}
	log.FromContext(ctx).V(1).Info("generated OVSNetwork", "object", ovsNetwork)
	return ovsNetwork
}

// SetupWithManager sets up the controller with the Manager.
func (r *SpectrumXRailPoolConfigHostFlowsReconciler) SetupWithManager(
	mgr ctrl.Manager,
	nodeName string,
	ovsWatcher <-chan event.GenericEvent,
) error {
	cfg := config.FromEnv()
	r.ownPod = types.NamespacedName{Namespace: cfg.PodNamespace, Name: cfg.PodName}
	railListerHandler := handler.EnqueueRequestsFromMapFunc(NewNodeRailLister(r.Client, nodeName).ListRailPoolConfigsForNode)

	nodeNameFilter := predicate.NewPredicateFuncs(func(obj client.Object) bool {
		return nodeName == obj.GetName()
	})

	cidrPool := &uns.Unstructured{}
	cidrPool.SetAPIVersion("nv-ipam.nvidia.com/v1alpha1")
	cidrPool.SetKind("CIDRPool")

	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha2.SpectrumXRailPoolConfig{}). // TODO: only reconcile objects that are related to this node
		Watches(
			&appsv1.DaemonSet{},
			handler.EnqueueRequestsFromMapFunc(r.flowcontrollerToRailConfigs),
			builder.WithPredicates(flowcontrollerTolerationsChanged()),
		).
		Watches(
			&v1.Node{},
			railListerHandler,
			builder.WithPredicates(
				predicate.And(predicate.LabelChangedPredicate{}, nodeNameFilter),
			),
		).
		Watches(
			&sriovv1.SriovNetworkNodeState{},
			railListerHandler,
			builder.WithPredicates(nodeNameFilter),
		).
		Watches(
			cidrPool,
			handler.EnqueueRequestsFromMapFunc(r.cidrPoolToRailConfigs),
			builder.WithPredicates(predicate.GenerationChangedPredicate{}),
		).
		WatchesRawSource(source.Channel(ovsWatcher, railListerHandler)).
		Named("spectrumxrailpoolconfig-host-flows").Complete(reconcile.AsReconciler[*v1alpha2.SpectrumXRailPoolConfig](r.Client, r))
}

type nodeRailLister struct {
	client   client.Client
	nodeName string
}

func NewNodeRailLister(client client.Client, nodeName string) *nodeRailLister {
	return &nodeRailLister{client: client, nodeName: nodeName}
}

func (r *nodeRailLister) ListRailPoolConfigsForNode(ctx context.Context, _ client.Object) []reconcile.Request {
	logger := log.FromContext(ctx)

	node := &v1.Node{}
	if err := r.client.Get(ctx, types.NamespacedName{Name: r.nodeName}, node); err != nil {
		return nil
	}

	list := &v1alpha2.SpectrumXRailPoolConfigList{}
	if err := r.client.List(ctx, list); err != nil {
		logger.Error(err, "failed to list SpectrumXRailPoolConfigs")
		return nil
	}

	requests := make([]reconcile.Request, 0)

	for _, rpc := range list.Items {
		for _, rt := range rpc.Spec.RailTopology {
			// Get the SriovNetworkNodePolicy
			nsn := types.NamespacedName{Namespace: rpc.Namespace, Name: rt.Name}
			snnp := sriovv1.SriovNetworkNodePolicy{}

			if err := r.client.Get(ctx, nsn, &snnp); err != nil {
				logger.Error(err, "failed to get SriovNetworkNodePolicy", "nsn", nsn)
				continue
			}

			// If the SriovNetworkNodePolicy selects this node, add the SpectrumXRailPoolConfig to the requests
			if labels.Set(snnp.Spec.NodeSelector).AsSelector().Matches(labels.Set(node.Labels)) {
				requests = append(requests, reconcile.Request{
					NamespacedName: types.NamespacedName{Namespace: rpc.Namespace, Name: rpc.Name},
				})
			}
		}
	}

	return requests
}
