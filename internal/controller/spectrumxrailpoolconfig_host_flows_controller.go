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
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	dmsv1 "github.com/Mellanox/dms-lib/api/v1alpha1"
	"github.com/Mellanox/dms-lib/pkg/device"

	"github.com/go-logr/logr"

	sriovv1 "github.com/k8snetworkplumbingwg/sriov-network-operator/api/v1"
	"github.com/k8snetworkplumbingwg/sriov-network-operator/pkg/apply"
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
	"k8s.io/apimachinery/pkg/util/sets"
	kscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/util/csaupgrade"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/cache"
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
	railBridgePrefix          = "br-rail-"
	railBridgeTemplate        = railBridgePrefix + "%s"
)

const SpectrumXRailPoolConfigControllerName = "SpectrumXRailPoolConfigController"

const (
	sriovNodePolicyType     = "SriovNetworkNodePolicy"
	sriovNetworkPoolConfig  = "SriovNetworkPoolConfig"
	ovsDataPathType         = "netdev"
	ovsNetworkInterfaceType = "doca"
	devlinkApplyOnPF        = "PF"
	devlinkCmodeRuntime     = "runtime"
	configValueTrue         = "true"
)

// Pools without an OVS configuration in their plan retain the legacy defaults.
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
	reader         client.Reader
	parentDSReader client.Reader
	Scheme         *runtime.Scheme
	exec           exec.API
	nicMode        func(pci string) string
	nodeName       string
	ownPod         types.NamespacedName
	// hostRoot prefixes safe-start install paths in tests; empty in production
	// where /var/lib/spectrum-x and the ovs drop-in dir are bind-mounted.
	hostRoot string
	discover func(context.Context) (device.Inventory, error)
}

func NewSpectrumXRailPoolConfigHostFlowsReconciler(
	client client.Client,
	scheme *runtime.Scheme,
	execAPI exec.API,
	nicMode func(pci string) string,
	nodeName string,
) *SpectrumXRailPoolConfigHostFlowsReconciler {
	return &SpectrumXRailPoolConfigHostFlowsReconciler{
		Client:   client,
		reader:   client,
		Scheme:   scheme,
		exec:     execAPI,
		nicMode:  nicMode,
		nodeName: nodeName,
		discover: discoverPlanInventory,
	}
}

// +kubebuilder:rbac:groups=spectrumx.nvidia.com,resources=spectrumxrailpoolconfigs,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=spectrumx.nvidia.com,resources=spectrumxrailpoolconfigs/finalizers,verbs=update
// +kubebuilder:rbac:groups=spectrumx.nvidia.com,resources=spectrumxrailpoolconfigs/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=sriovnetwork.openshift.io,resources=sriovnetworknodepolicies,verbs=create;patch;get;list;watch;update;delete
// +kubebuilder:rbac:groups=sriovnetwork.openshift.io,resources=sriovnetworkpoolconfigs,verbs=create;patch;get;list;watch;update;delete
// +kubebuilder:rbac:groups=sriovnetwork.openshift.io,resources=ovsnetworks,verbs=create;patch;get;list;watch;update;delete
// +kubebuilder:rbac:groups=sriovnetwork.openshift.io,resources=sriovnetworks,verbs=create;patch;get;delete
// +kubebuilder:rbac:groups=sriovnetwork.openshift.io,resources=sriovnetworknodestates,verbs=get;list;watch
// +kubebuilder:rbac:groups=core,resources=nodes,verbs=get;list;watch
// +kubebuilder:rbac:groups=core,resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=events,verbs=get;create;patch;update
// +kubebuilder:rbac:groups=apps,resources=daemonsets,verbs=get;list;watch;create;update
// +kubebuilder:rbac:groups=apps,resources=daemonsets,resourceNames=xplane-ds,verbs=delete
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
	if errors.Is(err, errNetworkTerminating) {
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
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

	var host *hostPlan
	if rpc.Spec.UntrustedHost {
		// The host plan supplies only OVS and XPlane settings. Neither applies in legacy mode.
		if err := r.removeXPlane(ctx, rpc); err != nil {
			return r.failReconcile(ctx, rpc, log, err, "failed to remove XPlane", localNodeSelected)
		}
	} else if rpc.Spec.DMSPlanParamsRef != "" {
		if !localNodeSelected {
			if err := r.releaseXPlaneRails(rpc); err != nil {
				return err
			}
			return r.syncEmptyPoolSelectors(ctx, rpc)
		}
		host, err = r.poolHostPlan(ctx, rpc)
		if err != nil {
			return r.failReconcile(ctx, rpc, log, err, "failed to build pool plan", localNodeSelected)
		}
	}
	if err := r.applyPoolConfig(ctx, rpc, host); err != nil {
		return r.failReconcile(ctx, rpc, log, err, "", localNodeSelected)
	}
	if err := r.reconcileRailTopologies(ctx, rpc, host); err != nil {
		if errors.Is(err, errNetworkTerminating) {
			return err
		}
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

// When a selector moves off all nodes, no selected daemon can compile the
// plan. Release the old nodes without replacing the pool's OVS settings.
func (r *SpectrumXRailPoolConfigHostFlowsReconciler) syncEmptyPoolSelectors(ctx context.Context, rpc *v1alpha2.SpectrumXRailPoolConfig) error {
	var nodes v1.NodeList
	if err := r.List(ctx, &nodes, client.MatchingLabels(rpc.Spec.NodeSelector)); err != nil || len(nodes.Items) != 0 {
		return err
	}

	if err := r.suspendXPlane(ctx, rpc); err != nil {
		return err
	}

	pool := &sriovv1.SriovNetworkPoolConfig{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(rpc), pool); err != nil {
		return client.IgnoreNotFound(err)
	}
	if pool.Labels[labelOwnerName] != rpc.Name {
		return nil
	}
	selector := &metav1.LabelSelector{MatchLabels: rpc.Spec.NodeSelector}
	if !equality.Semantic.DeepEqual(pool.Spec.NodeSelector, selector) {
		patch := client.MergeFromWithOptions(pool.DeepCopy(), client.MergeFromWithOptimisticLock{})
		pool.Spec.NodeSelector = selector
		if err := r.Patch(ctx, pool, patch); err != nil {
			return err
		}
	}
	// Keep ownership of individual policy selector keys with the usual
	// server-side apply manager so later reconciles can remove them.
	if err := r.reconcileRailTopologies(ctx, rpc, nil); err != nil {
		return err
	}
	return r.deleteRemovedRailTopologies(ctx, rpc)
}

// applyPoolConfig generates and patches the SriovNetworkPoolConfig owned by rpc.
func (r *SpectrumXRailPoolConfigHostFlowsReconciler) applyPoolConfig(ctx context.Context, rpc *v1alpha2.SpectrumXRailPoolConfig, host *hostPlan) error {
	log := log.FromContext(ctx)
	base := defaultOvsConfig
	if host != nil {
		var err error
		base, err = planOvsConfig(host.compiled.Info().Parameters)
		if err != nil {
			return err
		}
	}
	poolConfig := r.generateSRIOVNetworkPoolConfig(ctx, rpc, base)
	poolConfig.SetGroupVersionKind(sriovv1.GroupVersion.WithKind(sriovNetworkPoolConfig))
	poolConfig.Labels = map[string]string{labelOwnerName: rpc.Name}
	log.V(1).Info("patching SriovNetworkPoolConfig", "name", poolConfig.Name)
	return r.applySriovConfig(ctx, poolConfig, rpc.Spec.UntrustedHost)
}

// The SR-IOV types encode empty value structs even with omitempty. On a
// mode switch, apply must omit these fields to remove their previous values.
// An empty OVS object can also default hw-offload back to true.
func sriovConfigForWrite(desired client.Object, untrusted bool) (client.Object, error) {
	if !untrusted {
		return desired, nil
	}
	obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(desired)
	if err != nil {
		return nil, err
	}
	for _, field := range []string{"ovsHardwareOffloadConfig", "devlinkParams", "bridge"} {
		uns.RemoveNestedField(obj, "spec", field)
	}
	return &uns.Unstructured{Object: obj}, nil
}

func (r *SpectrumXRailPoolConfigHostFlowsReconciler) applySriovConfig(ctx context.Context, desired client.Object, untrusted bool) error {
	desired, err := sriovConfigForWrite(desired, untrusted)
	if err != nil {
		return err
	}
	if err := r.Patch(ctx, desired, client.Apply, client.ForceOwnership, client.FieldOwner(SpectrumXRailPoolConfigControllerName)); err != nil { //nolint:staticcheck // No typed apply configurations for these CRDs.
		return fmt.Errorf("error while patching %s %s: %w", desired.GetObjectKind().GroupVersionKind().String(), client.ObjectKeyFromObject(desired), err)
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
		useOwnedRails := rpc.Spec.DMSPlanParamsRef != "" || rpc.Spec.UntrustedHost
		if useOwnedRails {
			if err := r.releaseXPlaneRails(rpc); err != nil {
				return true, err
			}
		}
		for _, rt := range rpc.Spec.RailTopology {
			var err error
			if !useOwnedRails && len(rt.NicSelector.PfNames) > 1 {
				err = r.cleanupXPlaneBridges(ctx, &rt)
			}
			if err == nil {
				err = r.deleteRailTopologyResources(ctx, rpc, rt.Name)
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

func (r *SpectrumXRailPoolConfigHostFlowsReconciler) reconcileRailTopologies(ctx context.Context, rpc *v1alpha2.SpectrumXRailPoolConfig, host *hostPlan) error {
	log := log.FromContext(ctx)
	for _, rt := range rpc.Spec.RailTopology {
		log.V(1).Info("reconciling rail topology", "railTopology", rt.Name)
		err := r.reconcileRailTopology(ctx, rpc, rt, host)
		if err != nil {
			return fmt.Errorf("reconcile rail %s: %w", rt.Name, err)
		}
	}
	if host == nil {
		return nil
	}
	if err := r.pruneXPlaneRails(rpc.UID, rpc.Spec.RailTopology); err != nil {
		return err
	}
	multiplane, ready := false, true
	for i := range rpc.Spec.RailTopology {
		rt := &rpc.Spec.RailTopology[i]
		if len(rt.NicSelector.PfNames) < 2 {
			continue
		}
		multiplane = true
		configured, err := r.configureXPlane(ctx, rpc, rt)
		if err != nil {
			return err
		}
		ready = ready && configured
	}
	if !multiplane {
		return r.suspendXPlane(ctx, rpc)
	}
	if ready {
		return r.deployXplane(ctx, rpc, host, config.FromEnv())
	}
	return nil
}

func (r *SpectrumXRailPoolConfigHostFlowsReconciler) reconcileRailTopology(ctx context.Context, rpc *v1alpha2.SpectrumXRailPoolConfig, rt v1alpha2.RailTopology, host *hostPlan) error {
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
	existingPolicy, err := r.getControllerOwnedPolicy(ctx, client.ObjectKey{Namespace: namespace, Name: rt.Name})
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}

	// Primary policy: first PF with numVfs VFs for GPU-to-GPU RDMA traffic.
	log.V(1).Info("generating primary SriovNetworkNodePolicy", "railTopology", rt.Name, "pf", firstPF, "numVfs", spec.NumVfs)
	policy := r.generateSRIOVNetworkNodePolicy(ctx, spec, &rt, rt.Name, rt.Name, []string{firstPF}, spec.NumVfs, isMultiplane, namespace)
	policy.Labels = ownerLabels

	if err := r.writePrimaryPolicy(ctx, policy, existingPolicy, spec.UntrustedHost); err != nil {
		return err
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
		if err := r.applySriovConfig(ctx, secondaryPolicy, spec.UntrustedHost); err != nil {
			return err
		}
	}

	// With no selected worker, syncEmptyPoolSelectors only has enough
	// information to update policy selectors. Preserve the planned network.
	if !spec.UntrustedHost && spec.DMSPlanParamsRef != "" && host == nil {
		return nil
	}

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

	if err := r.reconcileRailNetwork(ctx, rpc, &rt, ownerLabels, railMetaPlugins(&rt, addVRF, spec, host)); err != nil {
		return err
	}

	// Keep the original per-rail deployment flow for pools without a plan.
	if isMultiplane && !rpc.Spec.UntrustedHost && rpc.Spec.DMSPlanParamsRef == "" {
		ready, err := r.configureXPlane(ctx, rpc, &rt)
		if err != nil {
			return err
		}
		if ready {
			return r.deployXplane(ctx, rpc, nil, config.FromEnv())
		}
	}
	log.V(1).Info("reconcileRailTopology completed", "railTopology", rt.Name)
	return nil
}

func (r *SpectrumXRailPoolConfigHostFlowsReconciler) writePrimaryPolicy(
	ctx context.Context, desired, existing *sriovv1.SriovNetworkNodePolicy, untrusted bool,
) error {
	key := client.ObjectKeyFromObject(desired)
	manager := SpectrumXRailPoolConfigControllerName
	if existing == nil {
		// Create atomically rejects a policy created after the ownership check.
		obj, err := sriovConfigForWrite(desired, untrusted)
		if err != nil {
			return err
		}
		if err := r.Create(ctx, obj, client.FieldOwner(manager)); err != nil {
			return fmt.Errorf("failed to create primary SriovNetworkNodePolicy %s: %w", key, err)
		}
		return nil
	}

	// Create records an Update field manager. Transfer its fields to Apply
	// so omission still clears trusted-host settings on a mode switch.
	upgrade, err := csaupgrade.UpgradeManagedFieldsPatch(existing, sets.New(manager), manager)
	if err != nil {
		return fmt.Errorf("failed to prepare primary SriovNetworkNodePolicy %s for apply: %w", key, err)
	}
	if upgrade != nil {
		if err := r.Patch(ctx, existing, client.RawPatch(types.JSONPatchType, upgrade)); err != nil {
			return fmt.Errorf("failed to upgrade ownership of primary SriovNetworkNodePolicy %s: %w", key, err)
		}
	}
	// Fail if the policy changed after the ownership check or upgrade.
	desired.ResourceVersion = existing.ResourceVersion
	return r.applySriovConfig(ctx, desired, untrusted)
}

type railNetwork interface {
	client.Object
	NetworkNamespace() string
}

var errNetworkTerminating = errors.New("waiting for rail network deletion")

func ownsRailNetwork(network railNetwork, pool string) bool {
	labels := network.GetLabels()
	// OVSNetworks predating split policies only carried the owner label.
	_, ovs := network.(*sriovv1.OVSNetwork)
	rail := labels[labelRailTopologyName]
	return labels[labelOwnerName] == pool && (rail == network.GetName() || (ovs && rail == ""))
}

func (r *SpectrumXRailPoolConfigHostFlowsReconciler) reconcileRailNetwork(
	ctx context.Context, rpc *v1alpha2.SpectrumXRailPoolConfig, rt *v1alpha2.RailTopology, ownerLabels map[string]string, metaPlugins string,
) error {
	key := types.NamespacedName{Name: rt.Name, Namespace: rpc.Namespace}
	var network, previous railNetwork = &sriovv1.OVSNetwork{}, &sriovv1.SriovNetwork{}
	if rpc.Spec.UntrustedHost {
		network, previous = previous, network
	}
	err := r.reader.Get(ctx, key, network)
	create := apierrors.IsNotFound(err)
	if err != nil && !create {
		return err
	}
	var before client.Object
	if !create {
		if !ownsRailNetwork(network, rpc.Name) {
			return fmt.Errorf("%T %s is not owned by pool %s", network, key, rpc.Name)
		}
		if !network.GetDeletionTimestamp().IsZero() {
			return errNetworkTerminating
		}
		before = network.DeepCopyObject().(client.Object)
	}

	// Both kinds manage the same NetworkAttachmentDefinition. Its old finalizer
	// must finish before the new network can safely publish a replacement.
	if err := r.reader.Get(ctx, key, previous); err == nil {
		if ownsRailNetwork(previous, rpc.Name) {
			if !previous.GetDeletionTimestamp().IsZero() {
				return errNetworkTerminating
			}
			if err := r.deleteObserved(ctx, previous); err != nil {
				return err
			}
			if len(previous.GetFinalizers()) != 0 {
				return errNetworkTerminating
			}
		} else if cmp.Or(previous.NetworkNamespace(), key.Namespace) == cmp.Or(rpc.Spec.NetworkNamespace, key.Namespace) {
			return fmt.Errorf("%T %s already targets this NetworkAttachmentDefinition", previous, key)
		}
	} else if !apierrors.IsNotFound(err) {
		return err
	}

	// Preserve SR-IOV defaults, finalizers and fields managed by other clients.
	configureRailNetwork(network, rpc, rt, metaPlugins)
	if create {
		network.SetLabels(ownerLabels)
		return r.Create(ctx, network)
	}
	if _, multi := ownerLabels[labelMultiplane]; !multi {
		delete(network.GetLabels(), labelMultiplane)
	}
	maps.Copy(network.GetLabels(), ownerLabels)
	if equality.Semantic.DeepEqual(network, before) {
		return nil
	}
	return r.Patch(ctx, network, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
}

// Only delete the exact object whose ownership we checked.
func (r *SpectrumXRailPoolConfigHostFlowsReconciler) deleteObserved(ctx context.Context, obj client.Object) error {
	uid, rv := obj.GetUID(), obj.GetResourceVersion()
	return client.IgnoreNotFound(r.Delete(ctx, obj, client.Preconditions{UID: &uid, ResourceVersion: &rv}))
}

func (r *SpectrumXRailPoolConfigHostFlowsReconciler) configureXPlane(ctx context.Context, rpc *v1alpha2.SpectrumXRailPoolConfig, rt *v1alpha2.RailTopology) (bool, error) {
	spec := &rpc.Spec
	log := log.FromContext(ctx)
	log.V(1).Info("configureXPlane started", "railTopology", rt.Name, "nodeName", r.nodeName)

	// Install the OVS safe-start hook early so the next ovs-vswitchd start is
	// protected even if we are still waiting on SriovNetworkNodeState/switchdev.
	if err := ovssafestart.EnsureInstalled(r.hostRoot); err != nil {
		return false, fmt.Errorf("failed to install ovs safe-start hook: %w", err)
	}

	node := &v1.Node{}
	if err := r.Get(ctx, types.NamespacedName{Name: r.nodeName}, node); err != nil {
		if apierrors.IsNotFound(err) {
			log.V(1).Info("local node is not part of this pool, skipping xplane configuration", "nodeName", r.nodeName)
			return false, nil
		}
		return false, fmt.Errorf("failed to get local node %s: %w", r.nodeName, err)
	}
	if !labels.Set(spec.NodeSelector).AsSelector().Matches(labels.Set(node.Labels)) {
		log.V(1).Info("local node is not part of this pool, skipping xplane configuration", "nodeName", r.nodeName)
		return false, nil
	}

	localNodeState := &sriovv1.SriovNetworkNodeState{}
	nsn := types.NamespacedName{Name: r.nodeName, Namespace: rpc.Namespace}
	if err := r.Get(ctx, nsn, localNodeState); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("failed to get SriovNetworkNodeState for node %s: %w", r.nodeName, err)
	}

	ready, err := r.xplanePFsReady(localNodeState, rt.NicSelector.PfNames, spec.DMSPlanParamsRef != "")
	if err != nil {
		return false, err
	}
	if !ready {
		log.Info("waiting for PFs to enter switchdev before creating xplane bridges",
			"railTopology", rt.Name, "pfNames", rt.NicSelector.PfNames)
		return false, nil
	}

	log.V(1).Info("creating xplane bridges", "railTopology", rt.Name)
	err = r.createXPlaneBridges(ctx, rpc.UID, rt)
	if err != nil {
		return false, fmt.Errorf("failed to create X-Plane bridges: %w", err)
	}
	log.V(1).Info("configureXPlane completed", "railTopology", rt.Name)
	return true, nil
}

// A node state can still describe the previous boot. Before a plan brings
// up DOCA ports, wait for SR-IOV and verify the host's current eSwitch mode.
func (r *SpectrumXRailPoolConfigHostFlowsReconciler) xplanePFsReady(state *sriovv1.SriovNetworkNodeState, pfNames []string, planned bool) (bool, error) {
	if state == nil || len(pfNames) == 0 {
		return false, nil
	}
	if planned && state.Status.SyncStatus != string(v1alpha2.SyncStatusSucceeded) {
		return false, nil
	}
	byName := make(map[string]*sriovv1.InterfaceExt, len(state.Status.Interfaces))
	for i := range state.Status.Interfaces {
		iface := &state.Status.Interfaces[i]
		byName[iface.Name] = iface
	}
	for _, name := range pfNames {
		pf := byName[name]
		if pf == nil || pf.EswitchMode != sriovv1.ESwithModeSwitchDev {
			if planned {
				return false, fmt.Errorf("SR-IOV succeeded but PF %s is missing or not in switchdev", name)
			}
			return false, nil
		}
		if planned && (pf.PciAddress == "" || r.nicMode == nil || r.nicMode(pf.PciAddress) != sriovv1.ESwithModeSwitchDev) {
			// A change on the host alone need not trigger another node state event.
			return false, fmt.Errorf("cannot confirm live switchdev mode for PF %s (%s)", name, pf.PciAddress)
		}
	}
	return true, nil
}

// An empty node selector term matches no nodes. Retain the owned DaemonSet
// without scheduling pods while there are no workers or no multiplane rails.
var noXPlaneNodes = &v1.Affinity{NodeAffinity: &v1.NodeAffinity{
	RequiredDuringSchedulingIgnoredDuringExecution: &v1.NodeSelector{NodeSelectorTerms: []v1.NodeSelectorTerm{{}}},
}}

func (r *SpectrumXRailPoolConfigHostFlowsReconciler) removeXPlane(ctx context.Context, rpc *v1alpha2.SpectrumXRailPoolConfig) error {
	ds := &appsv1.DaemonSet{}
	key := types.NamespacedName{Namespace: rpc.Namespace, Name: xplaneDaemonSetName}
	if err := r.reader.Get(ctx, key, ds); client.IgnoreNotFound(err) != nil {
		return err
	}
	if metav1.IsControlledBy(ds, rpc) {
		if err := r.deleteObserved(ctx, ds); err != nil {
			return err
		}
	}
	// Another worker may already have removed the shared DaemonSet.
	return r.releaseXPlaneRails(rpc)
}

func (r *SpectrumXRailPoolConfigHostFlowsReconciler) suspendXPlane(ctx context.Context, rpc *v1alpha2.SpectrumXRailPoolConfig) error {
	ds := &appsv1.DaemonSet{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: rpc.Namespace, Name: xplaneDaemonSetName}, ds); err != nil {
		return client.IgnoreNotFound(err)
	}
	spec := &ds.Spec.Template.Spec
	if !metav1.IsControlledBy(ds, rpc) || (maps.Equal(spec.NodeSelector, rpc.Spec.NodeSelector) && equality.Semantic.DeepEqual(spec.Affinity, noXPlaneNodes)) {
		return nil
	}
	spec.NodeSelector = rpc.Spec.NodeSelector
	spec.Affinity = noXPlaneNodes.DeepCopy()
	return r.Update(ctx, ds)
}

func (r *SpectrumXRailPoolConfigHostFlowsReconciler) deployXplane(ctx context.Context, poolConfig *v1alpha2.SpectrumXRailPoolConfig,
	host *hostPlan, cfg *config.OperatorConfig,
) error {
	logger := log.FromContext(ctx)
	logger.Info("Deploying Xplane Service")
	tolerations, err := r.flowcontrollerTolerations(ctx)
	if err != nil {
		return err
	}
	planConfig, err := r.prepareXplaneConfig(ctx, poolConfig, host)
	if err != nil {
		return err
	}
	data := render.MakeRenderData()
	data.Data["PlanConfig"] = planConfig
	data.Data["Namespace"] = poolConfig.Namespace
	data.Data["ImagePullSecrets"] = cfg.ImagePullSecrets
	data.Data["Image"] = fmt.Sprintf("%s/%s:%s", cfg.XPlaneRepository, cfg.XPlaneImage, cfg.XPlaneVersion)

	objs, err := render.RenderDir("manifests/state-xplane", &data)
	if err != nil {
		return fmt.Errorf("failed to render xplane manifests: %w", err)
	}
	// Sync DaemonSets
	for _, obj := range objs {
		err = syncDsObject(ctx, r.Client, r.Scheme, poolConfig, obj, tolerations)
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
			maps.Equal(in.Spec.Template.Spec.NodeSelector, ds.Spec.Template.Spec.NodeSelector) &&
			!equality.Semantic.DeepEqual(ds.Spec.Template.Spec.Affinity, noXPlaneNodes) &&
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

func (r *SpectrumXRailPoolConfigHostFlowsReconciler) createXPlaneBridges(ctx context.Context, poolUID types.UID, rt *v1alpha2.RailTopology) error {
	log := log.FromContext(ctx)
	log.Info("createXPlaneBridges(): xplane bridges configuration started")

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
			" -- br-set-external-id %s bridge-id %s"+
			" -- br-set-external-id %s spectrum-x-pool %s",
		brName, brName, ovsDataPathType, brName, brName, brName, poolUID,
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
				" external_ids:xplane-uplink=true external_ids:spectrum-x-pool=%s",
			xplaneBridge, pfName, pfName, rt.MTU, planeID, rt.Name, poolUID,
		)); err != nil {
			log.Error(err, "failed to add uplink patch port to bridge", "PF name", pfName, "bridge name", xplaneBridge)
			if errors.Is(err, exec.ErrTimeout) {
				return fmt.Errorf("failed to add port %s to bridge %s: %w", pfName, xplaneBridge, err)
			}
			continue
		}
	}

	patchXplanePort, patchRailPort := xplanePatchNames(brName)
	if _, err := r.exec.Execute(fmt.Sprintf(
		"ovs-vsctl"+
			" --may-exist add-port %s %s"+
			" -- set Interface %s"+
			" type=patch"+
			" options:peer=%s"+
			" mtu_request=%d"+
			" external_ids:xplane-group-id=%s"+
			" external_ids:xplane-downlink=patch external_ids:spectrum-x-pool=%s"+
			" -- --may-exist add-port %s %s"+
			" -- set Interface %s"+
			" type=patch"+
			" options:peer=%s"+
			" mtu_request=%d",
		xplaneBridge, patchXplanePort, patchXplanePort, patchRailPort, rt.MTU, rt.Name, poolUID, brName, patchRailPort, patchRailPort, patchXplanePort, rt.MTU,
	)); err != nil {
		log.Error(err, "failed to add patch port to bridge", "PF name", patchXplanePort, "bridge name", xplaneBridge)
		if errors.Is(err, exec.ErrTimeout) {
			return fmt.Errorf("failed to add patch ports for bridge %s: %w", brName, err)
		}
	}

	return nil
}

// Shared policies may already be gone. Node state tells us whether this
// daemon ever participated, and the OVS pool UID identifies what it owns.
func (r *SpectrumXRailPoolConfigHostFlowsReconciler) releaseXPlaneRails(rpc *v1alpha2.SpectrumXRailPoolConfig) error {
	if current, _ := state.GetNodeState(rpc.Status.NodeStates, r.nodeName); current == nil {
		return nil
	}
	if rpc.Spec.UntrustedHost {
		// Legacy hosts can run without OVS. The ovs-vswitchd watcher
		// triggers another reconciliation when OVS starts again.
		if _, err := os.Stat(filepath.Join(r.hostRoot, "/var/run/openvswitch/db.sock")); os.IsNotExist(err) {
			return r.removeXplaneConfig(rpc.UID)
		} else if err != nil {
			return err
		}
	}
	return r.pruneXPlaneRails(rpc.UID, nil)
}

// The rail bridge records local ownership across daemon restarts. A worker
// leaving the pool has no desired rails, even if another worker still uses them.
func (r *SpectrumXRailPoolConfigHostFlowsReconciler) pruneXPlaneRails(uid types.UID, rails []v1alpha2.RailTopology) error {
	desired := make(map[string]bool)
	for _, rail := range rails {
		if len(rail.NicSelector.PfNames) > 1 {
			desired[rail.Name] = true
		}
	}
	bridges, err := r.exec.Execute(fmt.Sprintf("ovs-vsctl --bare --columns=name find Bridge external_ids:spectrum-x-pool=%s", uid))
	if err != nil {
		return fmt.Errorf("list local rail bridges: %w", err)
	}
	var stale []string
	for bridge := range strings.SplitSeq(bridges, "\n") {
		group, ok := strings.CutPrefix(bridge, railBridgePrefix)
		if !ok || desired[group] {
			continue
		}
		if !railGroupName.MatchString(group) {
			return fmt.Errorf("invalid local rail bridge %q", bridge)
		}
		stale = append(stale, group)
	}
	if len(desired) == 0 || len(stale) != 0 {
		if err := r.removeXplaneConfig(uid); err != nil {
			return err
		}
	}
	for _, group := range stale {
		if err := r.removeXPlaneRail(uid, group, len(desired) == 0); err != nil {
			return fmt.Errorf("remove local rail %q: %w", group, err)
		}
	}
	return nil
}

// Remove the rail bridge and its ports on br-xplane together so a failed
// transaction retains the ownership record for the next reconciliation.
func (r *SpectrumXRailPoolConfigHostFlowsReconciler) removeXPlaneRail(uid types.UID, group string, removeEmptyBridge bool) error {
	bridge := railBridgePrefix + group
	ports, err := r.exec.Execute(fmt.Sprintf("ovs-vsctl --bare --columns=name find Interface external_ids:spectrum-x-pool=%s external_ids:xplane-group-id=%s", uid, group))
	if err != nil {
		return err
	}
	var cmd strings.Builder
	fmt.Fprintf(&cmd, "ovs-vsctl --timeout=5 -- wait-until Bridge %s external_ids:spectrum-x-pool=%s", bridge, uid)
	for port := range strings.SplitSeq(ports, "\n") {
		if port == "" {
			continue
		}
		if strings.HasPrefix(port, "-") || !railGroupName.MatchString(port) {
			return fmt.Errorf("invalid local XPlane port %q", port)
		}
		fmt.Fprintf(&cmd, " -- wait-until Interface %s external_ids:spectrum-x-pool=%s external_ids:xplane-group-id=%s -- --if-exists del-port %s %s", port, uid, group, xplaneBridge, port)
	}
	fmt.Fprintf(&cmd, " -- del-br %s", bridge)
	if removeEmptyBridge {
		fmt.Fprintf(&cmd, " -- --if-exists get Bridge %s ports -- --if-exists get Port %s _uuid", xplaneBridge, xplaneBridge)
	}
	remaining, err := r.exec.Execute(cmd.String())
	if err != nil || !removeEmptyBridge {
		return err
	}
	// A bridge always has its internal port. Recheck that it is the only
	// port in the deletion transaction to protect other rails.
	ids, internal, ok := strings.Cut(remaining, "\n")
	if ok && ids == "["+internal+"]" {
		_, err = r.exec.Execute("ovs-vsctl --timeout=5 -- --id=@local get Port br-xplane -- wait-until Bridge br-xplane ports=@local -- del-br br-xplane")
	}
	return err
}

// cleanupXPlaneBridges retains the legacy teardown for pools without a plan.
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

func (r *SpectrumXRailPoolConfigHostFlowsReconciler) deleteRailTopologyResources(ctx context.Context, rpc *v1alpha2.SpectrumXRailPoolConfig, rtName string) error {
	key := types.NamespacedName{Name: rtName, Namespace: rpc.Namespace}
	// Removed topologies are discovered through their policies. Keep them
	// until network cleanup has succeeded so a failed deletion can be retried.
	for _, network := range []railNetwork{&sriovv1.OVSNetwork{}, &sriovv1.SriovNetwork{}} {
		if err := r.reader.Get(ctx, key, network); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return err
		}
		if ownsRailNetwork(network, rpc.Name) {
			if err := r.deleteObserved(ctx, network); err != nil {
				return err
			}
		}
	}

	for _, name := range []string{rtName + unusedPolicySuffix, rtName} {
		policy := &sriovv1.SriovNetworkNodePolicy{}
		key.Name = name
		var err error
		if name == rtName {
			policy, err = r.getControllerOwnedPolicy(ctx, key)
		} else {
			err = r.reader.Get(ctx, key, policy)
		}
		switch {
		case apierrors.IsNotFound(err), errors.Is(err, errPolicyNotOwned):
			continue
		case err != nil:
			return err
		}
		if policy.Labels[labelOwnerName] == rpc.Name && cmp.Or(policy.Labels[labelRailTopologyName], policy.Name) == rtName {
			if err := r.deleteObserved(ctx, policy); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *SpectrumXRailPoolConfigHostFlowsReconciler) deleteRemovedRailTopologies(ctx context.Context, rpc *v1alpha2.SpectrumXRailPoolConfig) error {
	log := log.FromContext(ctx)
	log.V(1).Info("deleteRemovedRailTopologies started", "name", rpc.Name)

	multiplane := make(map[string]bool, len(rpc.Spec.RailTopology))
	for _, rt := range rpc.Spec.RailTopology {
		multiplane[rt.Name] = len(rt.NicSelector.PfNames) > 1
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

		if needsSecondary, exists := multiplane[rtName]; exists {
			if !needsSecondary && policy.Name == rtName+unusedPolicySuffix {
				if err := r.deleteObserved(ctx, &policy); err != nil {
					return err
				}
			}
			continue
		}
		if _, alreadyDeleted := deletedTopologies[rtName]; alreadyDeleted {
			continue
		}
		deletedTopologies[rtName] = struct{}{}

		log.V(1).Info("deleting removed rail topology", "railTopology", rtName)
		isMultiplane := policy.Labels[labelMultiplane] == labelMultiplaneValue ||
			(policy.Labels[labelRailTopologyName] == "" && len(policy.Spec.NicSelector.PfNames) > 1)
			// Plan-backed hosts reconcile local OVS ownership independently of
			// this shared policy, which any worker can delete.
		if isMultiplane && !rpc.Spec.UntrustedHost && rpc.Spec.DMSPlanParamsRef == "" {
			local, err := r.localNodeMatchesSelector(ctx, policy.Spec.NodeSelector)
			if err != nil {
				return err
			}
			if local {
				if err := r.cleanupXPlaneBridges(ctx, &v1alpha2.RailTopology{Name: rtName}); err != nil {
					return err
				}
			}
		}
		if err := r.deleteRailTopologyResources(ctx, rpc, rtName); err != nil {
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
		if !railPFsReady(nodeState, &rpc.Spec) {
			return r.patchSyncStatus(ctx, rpc, v1alpha2.SyncStatusInProgress)
		}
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

// SR-IOV can still report success for the previous mode while picking up
// the new policies. Check the PFs requested by this pool only.
func railPFsReady(node *sriovv1.SriovNetworkNodeState, spec *v1alpha2.SpectrumXRailPoolConfigSpec) bool {
	modes := make(map[string]string, len(node.Status.Interfaces))
	for i := range node.Status.Interfaces {
		iface := &node.Status.Interfaces[i]
		modes[iface.Name] = sriovv1.GetEswitchModeFromStatus(iface)
	}
	for _, rail := range spec.RailTopology {
		for _, pf := range rail.NicSelector.PfNames {
			mode, reported := modes[pf]
			if spec.UntrustedHost {
				if mode != sriovv1.ESwithModeLegacy {
					return false
				}
			} else if reported && mode != sriovv1.ESwithModeSwitchDev {
				// Older trusted pools can lack per-PF status.
				return false
			}
		}
	}
	return true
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
		if latest.UID != rpc.UID || (!latest.DeletionTimestamp.IsZero() && rpc.DeletionTimestamp.IsZero()) {
			return fmt.Errorf("rail pool was replaced or deleted during reconciliation")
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

// The profile supplies the entire base map. Explicit pool values win, including "false" and "0".
func planOvsConfig(parameters map[string]any) (map[string]string, error) {
	value, found := parameters["ovs_other_config"]
	if !found {
		return defaultOvsConfig, nil
	}
	settings, ok := value.(map[string]any)
	if !ok || len(settings) == 0 {
		return nil, fmt.Errorf("ovs_other_config must be a nonempty string map")
	}
	result := make(map[string]string, len(settings))
	for key, raw := range settings {
		text, ok := raw.(string)
		if !ok || key == "" {
			return nil, fmt.Errorf("invalid ovs_other_config entry %q, expected a string value", key)
		}
		result[key] = text
	}
	return result, nil
}

func (r *SpectrumXRailPoolConfigHostFlowsReconciler) generateSRIOVNetworkPoolConfig(ctx context.Context, rpc *v1alpha2.SpectrumXRailPoolConfig, base map[string]string) *sriovv1.SriovNetworkPoolConfig {
	nodeSelector := &metav1.LabelSelector{
		MatchLabels: rpc.Spec.NodeSelector,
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
		},
	}
	// OVS hardware offload is not used in legacy (untrusted host) mode.
	if !rpc.Spec.UntrustedHost {
		ovsConfig := maps.Clone(base)
		maps.Copy(ovsConfig, rpc.Spec.OvsConfig)
		nodePool.Spec.OvsHardwareOffloadConfig.OvsConfig = ovsConfig
	}

	log.FromContext(ctx).V(1).Info("generated SriovNetworkPoolConfig", "object", nodePool)
	return nodePool
}

var errPolicyNotOwned = errors.New("SriovNetworkNodePolicy is not owned by the controller")

// getControllerOwnedPolicy distinguishes a missing policy, an ownership mismatch and a read failure.
func (r *SpectrumXRailPoolConfigHostFlowsReconciler) getControllerOwnedPolicy(
	ctx context.Context, key client.ObjectKey,
) (*sriovv1.SriovNetworkNodePolicy, error) {
	existing := &sriovv1.SriovNetworkNodePolicy{}
	if err := r.reader.Get(ctx, key, existing); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, err
		}
		return nil, fmt.Errorf("failed to get SriovNetworkNodePolicy %s: %w", key, err)
	}
	for _, mf := range existing.GetManagedFields() {
		if mf.Manager == SpectrumXRailPoolConfigControllerName {
			return existing, nil
		}
	}
	return nil, fmt.Errorf("SriovNetworkNodePolicy %s already exists and is not owned by %s: %w",
		key, SpectrumXRailPoolConfigControllerName, errPolicyNotOwned)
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
		},
	}
	nodePolicy.SetGroupVersionKind(sriovv1.GroupVersion.WithKind(sriovNodePolicyType))
	if spec.UntrustedHost {
		nodePolicy.Spec.EswitchMode = sriovv1.ESwithModeLegacy
		return nodePolicy
	}

	nodePolicy.Spec.EswitchMode = sriovv1.ESwithModeSwitchDev
	// Spectrum-X requires hardware-managed flow steering (hmfs) on both SW PLB and HW multiplane.
	// HW multiplane additionally requires multiport e-switch.
	flowSteeringParam := sriovv1.DevlinkParam{
		Name: "flow_steering_mode", Value: "hmfs", Cmode: devlinkCmodeRuntime, ApplyOn: devlinkApplyOnPF,
	}
	eswMultiportParam := sriovv1.DevlinkParam{
		Name: "esw_multiport", Value: configValueTrue, Cmode: devlinkCmodeRuntime, ApplyOn: devlinkApplyOnPF,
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

// railIPAM returns the IPAM configuration of the rail topology.
func railIPAM(rt *v1alpha2.RailTopology) string {
	switch {
	case rt.IPAM != "":
		return rt.IPAM
	case rt.CidrPoolRef != "":
		return fmt.Sprintf(`{"type": "nv-ipam","poolName": %q, "poolType": "cidrpool"}`, rt.CidrPoolRef)
	}
	return ""
}

// railMetaPlugins returns the meta plugins configuration of the rail topology network.
func railMetaPlugins(rt *v1alpha2.RailTopology, addVRF bool, spec *v1alpha2.SpectrumXRailPoolConfigSpec, host *hostPlan) string {
	tos, includeToS := rdmaQoSToS, true
	tc, includeTC := rdmaQoSTC, true

	if !spec.UntrustedHost {
		if host != nil {
			if host.rdmaQoS.tos != nil {
				if *host.rdmaQoS.tos == -1 {
					includeToS = false
				} else {
					tos = *host.rdmaQoS.tos
				}
			}
			if host.rdmaQoS.tc != nil {
				if *host.rdmaQoS.tc == -1 {
					includeTC = false
				} else {
					tc = *host.rdmaQoS.tc
				}
			} else {
				xgs, _ := host.compiled.Info().Parameters["SP_XGS"].(bool)
				includeTC = !xgs
			}
		} else {
			includeTC = !spec.XGS
		}
	}

	var qosFields []string
	if includeToS {
		qosFields = append(qosFields, fmt.Sprintf(`"tos": %d`, tos))
	}
	if includeTC {
		qosFields = append(qosFields, fmt.Sprintf(`"tc": %d`, tc))
	}
	metaPlugins := fmt.Sprintf(`{"type": "rdma", "rdmaQoS": {%s}, "args": {"cni": {"rdmaDeviceName": %q}}}`, strings.Join(qosFields, ","), "rdma_"+rt.Name)
	if addVRF {
		metaPlugins += fmt.Sprintf(`, {"type": "vrf", "vrfname": %q}`, rt.Name)
	}
	return metaPlugins
}

func configureRailNetwork(network railNetwork, rpc *v1alpha2.SpectrumXRailPoolConfig, rt *v1alpha2.RailTopology, metaPlugins string) {
	network.SetName(rt.Name)
	network.SetNamespace(rpc.Namespace)
	ipam := railIPAM(rt)
	switch n := network.(type) {
	case *sriovv1.SriovNetwork:
		n.Spec.ResourceName = rt.Name
		n.Spec.NetworkNamespace = rpc.Spec.NetworkNamespace
		n.Spec.IPAM = ipam
		n.Spec.MetaPluginsConfig = metaPlugins
	case *sriovv1.OVSNetwork:
		n.Spec.ResourceName = rt.Name
		n.Spec.NetworkNamespace = rpc.Spec.NetworkNamespace
		n.Spec.IPAM = ipam
		n.Spec.MetaPluginsConfig = metaPlugins
		n.Spec.InterfaceType = ovsNetworkInterfaceType
		n.Spec.MTU = uint(rt.MTU)
		if len(rt.NicSelector.PfNames) > 1 {
			n.Spec.Bridge = fmt.Sprintf(railBridgeTemplate, rt.Name)
		} else {
			n.Spec.Bridge = ""
		}
	}
}

// SetupWithManager sets up the controller with the Manager.
func (r *SpectrumXRailPoolConfigHostFlowsReconciler) SetupWithManager(
	mgr ctrl.Manager,
	nodeName string,
	ovsWatcher <-chan event.GenericEvent,
) error {
	r.reader = mgr.GetAPIReader()
	if r.ownPod == (types.NamespacedName{}) {
		cfg := config.FromEnv()
		r.ownPod = types.NamespacedName{Namespace: cfg.PodNamespace, Name: cfg.PodName}
	}
	railListerHandler := handler.EnqueueRequestsFromMapFunc(NewNodeRailLister(r.Client, nodeName).ListRailPoolConfigsForNode)

	nodeNameFilter := predicate.NewPredicateFuncs(func(obj client.Object) bool {
		return nodeName == obj.GetName()
	})

	cidrPool := &uns.Unstructured{}
	cidrPool.SetAPIVersion("nv-ipam.nvidia.com/v1alpha1")
	cidrPool.SetKind("CIDRPool")

	ctrlBuilder := ctrl.NewControllerManagedBy(mgr).
		For(
			&v1alpha2.SpectrumXRailPoolConfig{},
			builder.WithPredicates(railPoolConfigChanged()),
		).
		// A peer may suspend XPlane while this worker still sees an active
		// DaemonSet in its cache. Reconcile once that spec change arrives.
		Owns(&appsv1.DaemonSet{}, builder.WithPredicates(
			predicate.GenerationChangedPredicate{},
			predicate.NewPredicateFuncs(func(obj client.Object) bool {
				ds, ok := obj.(*appsv1.DaemonSet)
				return ok && equality.Semantic.DeepEqual(ds.Spec.Template.Spec.Affinity, noXPlaneNodes)
			}),
		))
	if err := r.registerParentDaemonSetWatch(mgr, ctrlBuilder); err != nil {
		return err
	}

	return ctrlBuilder.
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
		Watches(&v1.Node{}, handler.EnqueueRequestsFromMapFunc(r.xplanePlanInputToPools), builder.WithPredicates(planNodePredicate())).
		Watches(&dmsv1.DMSPlanParams{}, handler.EnqueueRequestsFromMapFunc(r.xplanePlanInputToPools), builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&v1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(r.xplanePlanInputToPools)).
		WatchesRawSource(source.Channel(ovsWatcher, railListerHandler)).
		Named("spectrumxrailpoolconfig-host-flows").Complete(reconcile.AsReconciler[*v1alpha2.SpectrumXRailPoolConfig](r.Client, r))
}

func (r *SpectrumXRailPoolConfigHostFlowsReconciler) registerParentDaemonSetWatch(
	mgr ctrl.Manager,
	ctrlBuilder *builder.Builder,
) error {
	if r.ownPod.Namespace == "" || r.ownPod.Name == "" {
		return nil
	}
	lookupCtx, cancel := context.WithTimeout(context.Background(), ownerLookupTimeout)
	defer cancel()

	ownDSName, err := ResolveFlowControllerDaemonSetName(lookupCtx, r.reader, r.ownPod)
	if err != nil {
		return err
	}
	if ownDSName == xplaneDaemonSetName {
		r.parentDSReader = r.Client
		ctrlBuilder.Watches(
			&appsv1.DaemonSet{},
			handler.EnqueueRequestsFromMapFunc(r.flowcontrollerToRailConfigs),
			builder.WithPredicates(flowcontrollerTolerationsChanged()),
		)
		return nil
	}
	cacheOpts := ParentDaemonSetCacheOptions(r.ownPod, ownDSName)
	cacheOpts.HTTPClient = mgr.GetHTTPClient()
	cacheOpts.Scheme = mgr.GetScheme()
	cacheOpts.Mapper = mgr.GetRESTMapper()

	parentDSCache, err := cache.New(mgr.GetConfig(), cacheOpts)
	if err != nil {
		return fmt.Errorf("create parent DaemonSet cache: %w", err)
	}
	if err := mgr.Add(parentDSCache); err != nil {
		return fmt.Errorf("register parent DaemonSet cache: %w", err)
	}
	r.parentDSReader = parentDSCache
	ctrlBuilder.WatchesRawSource(source.Kind[client.Object](
		parentDSCache,
		&appsv1.DaemonSet{},
		handler.EnqueueRequestsFromMapFunc(r.flowcontrollerToRailConfigs),
		flowcontrollerTolerationsChanged(),
	))
	return nil
}

// railPoolConfigChanged skips status-only updates so per-node status patches do not re-trigger
// Reconcile across every other node, while still reconciling finalizer and deletion transitions.
func railPoolConfigChanged() predicate.Predicate {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			if e.ObjectOld == nil || e.ObjectNew == nil {
				return false
			}
			if e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration() {
				return true
			}
			if controllerutil.ContainsFinalizer(e.ObjectOld, finalizerName) !=
				controllerutil.ContainsFinalizer(e.ObjectNew, finalizerName) {
				return true
			}
			return e.ObjectOld.GetDeletionTimestamp().IsZero() != e.ObjectNew.GetDeletionTimestamp().IsZero()
		},
	}
}

type nodeRailLister struct {
	client   client.Client
	nodeName string
}

func NewNodeRailLister(client client.Client, nodeName string) *nodeRailLister {
	return &nodeRailLister{client: client, nodeName: nodeName}
}

func (r *nodeRailLister) ListRailPoolConfigsForNode(ctx context.Context, obj client.Object) []reconcile.Request {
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
		// The OVS PID watcher sends an empty event. A worker that left the
		// pool with OVS offline may still have tagged bridges to release.
		if obj == nil && rpc.Spec.UntrustedHost {
			if _, err := state.GetNodeState(rpc.Status.NodeStates, r.nodeName); err == nil {
				requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&rpc)})
				continue
			}
		}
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
