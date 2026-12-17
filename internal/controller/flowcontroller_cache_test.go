/*
 Copyright 2026, NVIDIA CORPORATION & AFFILIATES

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
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	gomock "github.com/golang/mock/gomock"
	sriovv1 "github.com/k8snetworkplumbingwg/sriov-network-operator/api/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/client-go/kubernetes/scheme"
	toolscache "k8s.io/client-go/tools/cache"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/Mellanox/spectrum-x-operator/api/v1alpha2"
	spxexec "github.com/Mellanox/spectrum-x-operator/pkg/exec"
	"github.com/Mellanox/spectrum-x-operator/pkg/state"
)

var installExtraSRIOVCRDsOnce sync.Once

func ensureExtraSRIOVCRDsInstalled() {
	installExtraSRIOVCRDsOnce.Do(func() {
		out, err := exec.Command(
			"go", "list", "-m", "-f", "{{.Dir}}",
			"github.com/k8snetworkplumbingwg/sriov-network-operator",
		).Output()
		Expect(err).NotTo(HaveOccurred())
		crdDir := filepath.Join(strings.TrimSpace(string(out)), "config", "crd", "bases")
		_, err = envtest.InstallCRDs(cfg, envtest.CRDInstallOptions{
			Paths: []string{
				filepath.Join(crdDir, "sriovnetwork.openshift.io_sriovnetworknodepolicies.yaml"),
				filepath.Join(crdDir, "sriovnetwork.openshift.io_sriovnetworknodestates.yaml"),
				filepath.Join(crdDir, "sriovnetwork.openshift.io_sriovnetworkpoolconfigs.yaml"),
				filepath.Join(crdDir, "sriovnetwork.openshift.io_ovsnetworks.yaml"),
				filepath.Join(crdDir, "sriovnetwork.openshift.io_sriovnetworks.yaml"),
			},
			ErrorIfPathMissing: true,
		})
		Expect(err).NotTo(HaveOccurred())

		cidrPoolCRD := &unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "apiextensions.k8s.io/v1",
				"kind":       "CustomResourceDefinition",
				"metadata": map[string]any{
					"name": "cidrpools.nv-ipam.nvidia.com",
				},
				"spec": map[string]any{
					"group": "nv-ipam.nvidia.com",
					"names": map[string]any{
						"plural":   "cidrpools",
						"singular": "cidrpool",
						"kind":     "CIDRPool",
						"listKind": "CIDRPoolList",
					},
					"scope": "Namespaced",
					"versions": []any{map[string]any{
						"name":    "v1alpha1",
						"served":  true,
						"storage": true,
						"schema": map[string]any{
							"openAPIV3Schema": map[string]any{
								"type":                                 "object",
								"x-kubernetes-preserve-unknown-fields": true,
							},
						},
					}},
				},
			},
		}
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, cidrPoolCRD))).To(Succeed())
		Eventually(func() error {
			list := &unstructured.UnstructuredList{}
			list.SetAPIVersion("nv-ipam.nvidia.com/v1alpha1")
			list.SetKind("CIDRPoolList")
			return k8sClient.List(ctx, list)
		}, 5*time.Second, 50*time.Millisecond).Should(Succeed())
	})
}

type poolConfigPatchCounterClient struct {
	client.Client
	patches *atomic.Int32
}

func (c *poolConfigPatchCounterClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if _, ok := obj.(*sriovv1.SriovNetworkPoolConfig); ok {
		c.patches.Add(1)
	}
	return c.Client.Patch(ctx, obj, patch, opts...)
}

func newScopedTestManager(nodeName string, ownPod types.NamespacedName) manager.Manager {
	skipValidation := true
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:     scheme.Scheme,
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Controller: ctrlconfig.Controller{SkipNameValidation: &skipValidation},
		Cache:      FlowControllerCacheOptions(nodeName, ownPod),
	})
	Expect(err).NotTo(HaveOccurred())
	return mgr
}

func startScopedTestManager(ctx context.Context, mgr manager.Manager) func() {
	mgrCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer GinkgoRecover()
		defer close(done)
		Expect(mgr.Start(mgrCtx)).To(Succeed())
	}()
	Expect(mgr.GetCache().WaitForCacheSync(mgrCtx)).To(BeTrue())
	return func() {
		cancel()
		<-done
	}
}

var _ = Describe("FlowControllerCacheOptions", func() {
	It("scopes SriovNetworkNodeState, Pod, and owned DaemonSet while trimming Node objects", func() {
		byObject := map[client.Object]cache.ByObject{}
		ownPod := types.NamespacedName{Namespace: "nvidia-network-operator", Name: "flowcontroller-abc"}
		AddFlowControllerCacheObjects(byObject, "gpu-node-01", ownPod)

		var nodeStateCfg, podCfg, dsCfg, nodeCfg cache.ByObject
		var hasNodeState, hasPod, hasDS, hasNode bool
		for obj, objCfg := range byObject {
			switch obj.(type) {
			case *sriovv1.SriovNetworkNodeState:
				nodeStateCfg, hasNodeState = objCfg, true
			case *corev1.Pod:
				podCfg, hasPod = objCfg, true
			case *appsv1.DaemonSet:
				dsCfg, hasDS = objCfg, true
			case *corev1.Node:
				nodeCfg, hasNode = objCfg, true
			}
		}

		Expect(hasNodeState).To(BeTrue())
		Expect(nodeStateCfg.Field.Matches(fields.Set{"metadata.name": "gpu-node-01"})).To(BeTrue())
		Expect(nodeStateCfg.Field.Matches(fields.Set{"metadata.name": "gpu-node-02"})).To(BeFalse())

		Expect(hasPod).To(BeTrue())
		Expect(podCfg.Namespaces).To(HaveKey("nvidia-network-operator"))
		Expect(podCfg.Namespaces).To(HaveLen(1))
		Expect(podCfg.Field.Matches(fields.Set{
			"metadata.name": "flowcontroller-abc",
			"spec.nodeName": "gpu-node-01",
		})).To(BeTrue())
		Expect(podCfg.Field.Matches(fields.Set{
			"metadata.name": "other-pod",
			"spec.nodeName": "gpu-node-01",
		})).To(BeFalse())

		Expect(hasDS).To(BeTrue())
		Expect(dsCfg.Namespaces).To(BeNil())
		Expect(dsCfg.Field.Matches(fields.Set{"metadata.name": "xplane-ds"})).To(BeTrue())
		Expect(dsCfg.Field.Matches(fields.Set{"metadata.name": "sriov-device-plugin"})).To(BeFalse())

		Expect(hasNode).To(BeTrue())
		Expect(nodeCfg.Field).To(BeNil())
		Expect(nodeCfg.Transform).NotTo(BeNil())
	})

	It("scopes ParentDaemonSetCacheOptions to own namespace and controlling DaemonSet with namespace fallback", func() {
		ownPod := types.NamespacedName{Namespace: "nvidia-network-operator", Name: "flowcontroller-abc"}

		scoped := ParentDaemonSetCacheOptions(ownPod, "spectrum-x-flowcontroller")
		var dsCfg cache.ByObject
		var hasDS bool
		for obj, objCfg := range scoped.ByObject {
			if _, ok := obj.(*appsv1.DaemonSet); ok {
				dsCfg, hasDS = objCfg, true
			}
		}
		Expect(hasDS).To(BeTrue())
		Expect(dsCfg.Namespaces).To(HaveKey("nvidia-network-operator"))
		Expect(dsCfg.Namespaces).To(HaveLen(1))
		Expect(dsCfg.Field.Matches(fields.Set{"metadata.name": "spectrum-x-flowcontroller"})).To(BeTrue())
		Expect(dsCfg.Field.Matches(fields.Set{"metadata.name": "sriov-device-plugin"})).To(BeFalse())

		fallback := ParentDaemonSetCacheOptions(ownPod, "")
		hasDS = false
		for obj, objCfg := range fallback.ByObject {
			if _, ok := obj.(*appsv1.DaemonSet); ok {
				dsCfg, hasDS = objCfg, true
			}
		}
		Expect(hasDS).To(BeTrue())
		Expect(dsCfg.Namespaces).To(HaveKey("nvidia-network-operator"))
		Expect(dsCfg.Field).To(BeNil())

		Expect(ParentDaemonSetCacheOptions(types.NamespacedName{}, "").ByObject).To(BeEmpty())
	})

	It("omits node field selectors when nodeName and ownPod are empty", func() {
		byObject := map[client.Object]cache.ByObject{}
		AddFlowControllerCacheObjects(byObject, "", types.NamespacedName{})
		Expect(byObject).To(HaveLen(2))
	})

	It("resolves the controlling DaemonSet name and falls back cleanly when absent", func() {
		isCtrl := true
		ownedPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "fc-pod",
				Namespace: "op-ns",
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: appsv1.SchemeGroupVersion.String(),
					Kind:       DaemonSet,
					Name:       "spectrum-x-flowcontroller",
					UID:        "ds-uid",
					Controller: &isCtrl,
				}},
			},
		}
		rsPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "rs-pod",
				Namespace: "op-ns",
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: appsv1.SchemeGroupVersion.String(),
					Kind:       "ReplicaSet",
					Name:       "some-rs",
					UID:        "rs-uid",
					Controller: &isCtrl,
				}},
			},
		}
		orphanPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "orphan-pod", Namespace: "op-ns"},
		}
		reader := client.Reader(fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(ownedPod, rsPod, orphanPod).Build())

		name, err := ResolveFlowControllerDaemonSetName(ctx, reader, types.NamespacedName{Namespace: "op-ns", Name: "fc-pod"})
		Expect(err).NotTo(HaveOccurred())
		Expect(name).To(Equal("spectrum-x-flowcontroller"))

		for _, key := range []types.NamespacedName{
			{},
			{Namespace: "op-ns", Name: "missing-pod"},
			{Namespace: "op-ns", Name: "rs-pod"},
			{Namespace: "op-ns", Name: "orphan-pod"},
		} {
			got, resolveErr := ResolveFlowControllerDaemonSetName(ctx, reader, key)
			Expect(resolveErr).NotTo(HaveOccurred())
			Expect(got).To(BeEmpty())
		}
	})

	It("trims Node spec, status, annotations, and managedFields including tombstones", func() {
		fullNode := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "gpu-node-01",
				Labels:      map[string]string{"pool": "spectrum-x"},
				Annotations: map[string]string{"large": "annotation"},
				ManagedFields: []metav1.ManagedFieldsEntry{
					{Manager: "kubelet"},
				},
			},
			Spec: corev1.NodeSpec{
				PodCIDR: "10.244.1.0/24",
			},
			Status: corev1.NodeStatus{
				Images: []corev1.ContainerImage{{Names: []string{"nvcr.io/nvidia/driver:latest"}, SizeBytes: 1 << 30}},
			},
		}

		out, err := trimNodeForCache(fullNode.DeepCopy())
		Expect(err).NotTo(HaveOccurred())
		trimmed := out.(*corev1.Node)
		Expect(trimmed.Name).To(Equal("gpu-node-01"))
		Expect(trimmed.Labels).To(Equal(map[string]string{"pool": "spectrum-x"}))
		Expect(trimmed.Annotations).To(BeEmpty())
		Expect(trimmed.ManagedFields).To(BeEmpty())
		Expect(trimmed.Spec).To(Equal(corev1.NodeSpec{}))
		Expect(trimmed.Status).To(Equal(corev1.NodeStatus{}))

		tombstoneOut, err := trimNodeForCache(toolscache.DeletedFinalStateUnknown{
			Key: "gpu-node-01",
			Obj: fullNode.DeepCopy(),
		})
		Expect(err).NotTo(HaveOccurred())
		tombstoneNode := tombstoneOut.(toolscache.DeletedFinalStateUnknown).Obj.(*corev1.Node)
		Expect(tombstoneNode.Labels).To(Equal(map[string]string{"pool": "spectrum-x"}))
		Expect(tombstoneNode.Status.Images).To(BeEmpty())
	})
})

var _ = Describe("railPoolConfigChanged predicate", func() {
	pred := railPoolConfigChanged()

	newRPC := func(gen int64, withFinalizer, deleting bool, stateVal v1alpha2.State) *v1alpha2.SpectrumXRailPoolConfig {
		rpc := &v1alpha2.SpectrumXRailPoolConfig{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "pool",
				Namespace:  "ns",
				Generation: gen,
			},
			Status: v1alpha2.SpectrumXRailPoolConfigStatus{
				SyncStatus: stateVal,
				NodeStates: []v1alpha2.NodeState{{Name: "node-a", State: stateVal, ObservedGeneration: gen}},
			},
		}
		if withFinalizer {
			controllerutil.AddFinalizer(rpc, finalizerName)
		}
		if deleting {
			now := metav1.Now()
			rpc.DeletionTimestamp = &now
		}
		return rpc
	}

	It("ignores status-only updates while passing generation, finalizer, and deletion transitions", func() {
		base := newRPC(1, true, false, v1alpha2.SyncStatusInProgress)
		statusChanged := newRPC(1, true, false, v1alpha2.SyncStatusSucceeded)
		Expect(pred.Update(event.UpdateEvent{ObjectOld: base, ObjectNew: statusChanged})).To(BeFalse())

		noFinalizer := newRPC(1, false, false, v1alpha2.SyncStatusUnknown)
		Expect(pred.Update(event.UpdateEvent{ObjectOld: noFinalizer, ObjectNew: base})).To(BeTrue())

		nextGen := newRPC(2, true, false, v1alpha2.SyncStatusSucceeded)
		Expect(pred.Update(event.UpdateEvent{ObjectOld: statusChanged, ObjectNew: nextGen})).To(BeTrue())

		deleting := newRPC(2, true, true, v1alpha2.SyncStatusSucceeded)
		Expect(pred.Update(event.UpdateEvent{ObjectOld: nextGen, ObjectNew: deleting})).To(BeTrue())

		Expect(pred.Create(event.CreateEvent{Object: noFinalizer})).To(BeTrue())
		Expect(pred.Delete(event.DeleteEvent{Object: deleting})).To(BeTrue())
	})
})

var _ = Describe("Node-scoped flowcontroller cache and reconciler against envtest", func() {
	var (
		directClient   client.Client
		testNS         string
		otherNS        string
		localNodeName  string
		remoteNodeName string
		poolLabelValue string
	)

	BeforeEach(func() {
		ensureExtraSRIOVCRDsInstalled()

		var err error
		directClient, err = client.New(cfg, client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())

		suffix := rand.String(6)
		testNS = "spx-cache-" + suffix
		otherNS = "spx-other-" + suffix
		localNodeName = "spx-local-" + suffix
		remoteNodeName = "spx-remote-" + suffix
		poolLabelValue = "pool-" + suffix

		for _, ns := range []string{testNS, otherNS} {
			nsName := ns
			Expect(directClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nsName}})).To(Succeed())
			DeferCleanup(func() {
				_ = directClient.Delete(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nsName}})
			})
		}

		for _, name := range []string{localNodeName, remoteNodeName} {
			nodeName := name
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:        nodeName,
					Labels:      map[string]string{"spectrumx-pool": poolLabelValue},
					Annotations: map[string]string{"heavy-annotation": strings.Repeat("x", 1024)},
				},
				Status: corev1.NodeStatus{
					Images: []corev1.ContainerImage{{Names: []string{"nvcr.io/nvidia/mofed:latest"}, SizeBytes: 500_000_000}},
				},
			}
			Expect(directClient.Create(ctx, node)).To(Succeed())
			node.Status.Images = []corev1.ContainerImage{{Names: []string{"nvcr.io/nvidia/mofed:latest"}, SizeBytes: 500_000_000}}
			Expect(directClient.Status().Update(ctx, node)).To(Succeed())
			DeferCleanup(func() {
				_ = directClient.Delete(context.Background(), &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName}})
			})
		}
	})

	DescribeTable("protects independently managed networks during untrustedHost changes and cleanup", func(untrusted bool) {
		rail := v1alpha2.RailTopology{Name: "rail0", MTU: 9000, NicSelector: v1alpha2.NicSelector{PfNames: []string{"pf0"}}}
		rpc := &v1alpha2.SpectrumXRailPoolConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: testNS},
			Spec: v1alpha2.SpectrumXRailPoolConfigSpec{
				NodeSelector: map[string]string{"spectrumx-pool": poolLabelValue}, NumVfs: 2,
				UntrustedHost: untrusted, NetworkNamespace: "workloads", RailTopology: []v1alpha2.RailTopology{rail},
			},
		}
		r := NewSpectrumXRailPoolConfigHostFlowsReconciler(directClient, scheme.Scheme, spxexec.NewMockAPI(gomock.NewController(GinkgoT())), nil, localNodeName)
		r.hostRoot = GinkgoT().TempDir()
		foreignPool := rpc.DeepCopy()
		foreignPool.Spec.NetworkNamespace = "other-workloads"
		var foreign, owned railNetwork
		if untrusted {
			foreign = &sriovv1.OVSNetwork{}
			foreign.SetLabels(map[string]string{labelOwnerName: rpc.Name, labelRailTopologyName: "another-rail"})
			owned = &sriovv1.SriovNetwork{}
		} else {
			foreign = &sriovv1.SriovNetwork{}
			owned = &sriovv1.OVSNetwork{}
		}
		configureRailNetwork(foreign, foreignPool, &rail, railMetaPlugins(&rail, false, &foreignPool.Spec, nil))
		Expect(directClient.Create(ctx, foreign)).To(Succeed())
		key := client.ObjectKeyFromObject(foreign)
		version := foreign.GetResourceVersion()
		rpc.Spec.NetworkNamespace = foreignPool.Spec.NetworkNamespace
		Expect(r.reconcileRailTopology(ctx, rpc, rail, nil)).To(MatchError(ContainSubstring("already targets")))
		Expect(apierrors.IsNotFound(directClient.Get(ctx, key, owned))).To(BeTrue())
		rpc.Spec.NetworkNamespace = "workloads"
		Expect(r.reconcileRailTopology(ctx, rpc, rail, nil)).To(Succeed())
		Expect(directClient.Get(ctx, key, owned)).To(Succeed())
		Expect(owned.GetLabels()).To(HaveKeyWithValue(labelOwnerName, rpc.Name))
		rpc.Spec.UntrustedHost = !untrusted
		Expect(r.reconcileRailTopology(ctx, rpc, rail, nil)).To(MatchError(ContainSubstring("not owned")))
		Expect(directClient.Get(ctx, key, owned)).To(Succeed())

		rpc.Spec.RailTopology = nil
		Expect(r.deleteRemovedRailTopologies(ctx, rpc)).To(Succeed())
		Expect(apierrors.IsNotFound(directClient.Get(ctx, key, owned))).To(BeTrue())
		Expect(directClient.Get(ctx, key, foreign)).To(Succeed())
		Expect(foreign.GetResourceVersion()).To(Equal(version))
	},
		Entry("with an unlabeled SriovNetwork", false),
		Entry("with an OVSNetwork labeled for a different rail", true),
	)

	It("clears obsolete network fields and removes the secondary policy when switching a narrowed rail to untrustedHost", func() {
		host := planTestHost(ctx)
		r := NewSpectrumXRailPoolConfigHostFlowsReconciler(directClient, scheme.Scheme, spxexec.NewMockAPI(gomock.NewController(GinkgoT())), nil, localNodeName)
		rail := v1alpha2.RailTopology{Name: "rail0", MTU: 9000, IPAM: `{"type":"custom"}`, NicSelector: v1alpha2.NicSelector{PfNames: []string{"pf0", "pf1"}}}
		rpc := &v1alpha2.SpectrumXRailPoolConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: testNS},
			Spec: v1alpha2.SpectrumXRailPoolConfigSpec{
				NodeSelector: map[string]string{"spectrumx-pool": poolLabelValue}, NumVfs: 2,
				NetworkNamespace: "workloads", DMSPlanParamsRef: "plan",
			},
		}
		Expect(r.reconcileRailTopology(ctx, rpc, rail, host)).To(Succeed())
		key := types.NamespacedName{Name: rail.Name, Namespace: testNS}
		ovs := &sriovv1.OVSNetwork{}
		Expect(directClient.Get(ctx, key, ovs)).To(Succeed())
		ovs.Spec.Vlan = 17
		Expect(directClient.Update(ctx, ovs)).To(Succeed())
		rail.IPAM = ""
		rpc.Spec.NetworkNamespace = ""
		Expect(r.reconcileRailTopology(ctx, rpc, rail, host)).To(Succeed())
		Expect(directClient.Get(ctx, key, ovs)).To(Succeed())
		Expect(ovs.Spec.NetworkNamespace).To(BeEmpty())
		Expect(ovs.Spec.IPAM).To(BeEmpty())
		Expect(ovs.Spec.Vlan).To(Equal(uint(17)))

		rpc.Spec.UntrustedHost = true
		rail.NicSelector.PfNames = []string{"pf0"}
		rpc.Spec.RailTopology = []v1alpha2.RailTopology{rail}
		Expect(r.reconcileRailTopology(ctx, rpc, rail, nil)).To(Succeed())
		Expect(r.deleteRemovedRailTopologies(ctx, rpc)).To(Succeed())
		policy := &sriovv1.SriovNetworkNodePolicy{}
		Expect(directClient.Get(ctx, key, policy)).To(Succeed())
		Expect(policy.Spec.EswitchMode).To(Equal(sriovv1.ESwithModeLegacy))
		Expect(policy.Spec.DevlinkParams.Params).To(BeEmpty())
		key.Name += unusedPolicySuffix
		Expect(apierrors.IsNotFound(directClient.Get(ctx, key, policy))).To(BeTrue())
	})

	It("preserves a user-defined primary policy during reconcile and cleanup", func() {
		r := NewSpectrumXRailPoolConfigHostFlowsReconciler(directClient, scheme.Scheme, nil, nil, localNodeName)
		rail := v1alpha2.RailTopology{Name: "rail0", MTU: 9000, NicSelector: v1alpha2.NicSelector{PfNames: []string{"pf0"}}}
		rpc := &v1alpha2.SpectrumXRailPoolConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: testNS},
			Spec: v1alpha2.SpectrumXRailPoolConfigSpec{
				NodeSelector: map[string]string{"spectrumx-pool": poolLabelValue}, NumVfs: 2,
			},
		}
		userPolicy := r.generateSRIOVNetworkNodePolicy(ctx, &rpc.Spec, &rail, rail.Name, rail.Name, []string{"pf9"}, 8, false, testNS)
		// Pool labels alone do not establish controller ownership.
		userPolicy.Labels = map[string]string{labelOwnerName: rpc.Name, labelRailTopologyName: rail.Name}
		Expect(directClient.Create(ctx, userPolicy, client.FieldOwner("user"))).To(Succeed())

		Expect(r.reconcileRailTopology(ctx, rpc, rail, nil)).To(MatchError(errPolicyNotOwned))
		Expect(r.deleteRailTopologyResources(ctx, rpc, rail.Name)).To(Succeed())

		got := &sriovv1.SriovNetworkNodePolicy{}
		Expect(directClient.Get(ctx, client.ObjectKeyFromObject(userPolicy), got)).To(Succeed())
		Expect(got.ResourceVersion).To(Equal(userPolicy.ResourceVersion))
	})

	It("does not overwrite a primary policy created after the ownership check", func() {
		r := NewSpectrumXRailPoolConfigHostFlowsReconciler(directClient, scheme.Scheme, nil, nil, localNodeName)
		rail := v1alpha2.RailTopology{Name: "rail0", MTU: 9000, NicSelector: v1alpha2.NicSelector{PfNames: []string{"pf0"}}}
		rpc := &v1alpha2.SpectrumXRailPoolConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: testNS},
			Spec: v1alpha2.SpectrumXRailPoolConfigSpec{
				NodeSelector: map[string]string{"spectrumx-pool": poolLabelValue}, NumVfs: 2,
			},
		}
		userPolicy := r.generateSRIOVNetworkNodePolicy(ctx, &rpc.Spec, &rail, rail.Name, rail.Name, []string{"pf9"}, 8, false, testNS)
		key := client.ObjectKeyFromObject(userPolicy)
		r.reader = interceptor.NewClient(fake.NewClientBuilder().WithScheme(scheme.Scheme).Build(), interceptor.Funcs{
			Get: func(ctx context.Context, _ client.WithWatch, name client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				err := directClient.Get(ctx, name, obj, opts...)
				if _, isPolicy := obj.(*sriovv1.SriovNetworkNodePolicy); isPolicy && name == key && apierrors.IsNotFound(err) {
					Expect(directClient.Create(ctx, userPolicy, client.FieldOwner("user"))).To(Succeed())
				}
				return err
			},
		})

		Expect(apierrors.IsAlreadyExists(r.reconcileRailTopology(ctx, rpc, rail, nil))).To(BeTrue())
		got := &sriovv1.SriovNetworkNodePolicy{}
		Expect(directClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.ResourceVersion).To(Equal(userPolicy.ResourceVersion))
	})

	It("propagates a primary policy read failure and deletes the owned policy on retry", func() {
		r := NewSpectrumXRailPoolConfigHostFlowsReconciler(directClient, scheme.Scheme, nil, nil, localNodeName)
		rail := v1alpha2.RailTopology{Name: "rail0", MTU: 9000, NicSelector: v1alpha2.NicSelector{PfNames: []string{"pf0"}}}
		rpc := &v1alpha2.SpectrumXRailPoolConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: testNS},
			Spec: v1alpha2.SpectrumXRailPoolConfigSpec{
				NodeSelector: map[string]string{"spectrumx-pool": poolLabelValue}, NumVfs: 2,
			},
		}
		Expect(r.reconcileRailTopology(ctx, rpc, rail, nil)).To(Succeed())
		key := client.ObjectKey{Namespace: testNS, Name: rail.Name}
		readErr := errors.New("temporary API read failure")
		r.reader = interceptor.NewClient(fake.NewClientBuilder().WithScheme(scheme.Scheme).Build(), interceptor.Funcs{
			Get: func(ctx context.Context, _ client.WithWatch, name client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, isPolicy := obj.(*sriovv1.SriovNetworkNodePolicy); isPolicy && name == key {
					return readErr
				}
				return directClient.Get(ctx, name, obj, opts...)
			},
		})

		Expect(r.reconcileRailTopology(ctx, rpc, rail, nil)).To(MatchError(readErr))
		Expect(r.deleteRailTopologyResources(ctx, rpc, rail.Name)).To(MatchError(readErr))
		Expect(directClient.Get(ctx, key, &sriovv1.SriovNetworkNodePolicy{})).To(Succeed())

		r.reader = directClient
		Expect(r.deleteRailTopologyResources(ctx, rpc, rail.Name)).To(Succeed())
		Expect(apierrors.IsNotFound(directClient.Get(ctx, key, &sriovv1.SriovNetworkNodePolicy{}))).To(BeTrue())
		Expect(r.deleteRailTopologyResources(ctx, rpc, rail.Name)).To(Succeed())
	})

	It("moves owned SR-IOV selectors off the old nodes when a plan-backed pool becomes empty", func() {
		host := planTestHost(ctx)
		r := NewSpectrumXRailPoolConfigHostFlowsReconciler(directClient, scheme.Scheme, nil, nil, localNodeName)
		rail := v1alpha2.RailTopology{Name: "rail0", MTU: 9000, NicSelector: v1alpha2.NicSelector{PfNames: []string{"pf0"}}}
		rpc := &v1alpha2.SpectrumXRailPoolConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: testNS, Finalizers: []string{finalizerName}},
			Spec: v1alpha2.SpectrumXRailPoolConfigSpec{
				NodeSelector: map[string]string{"spectrumx-pool": poolLabelValue}, DMSPlanParamsRef: "plan",
				NumVfs: 2, RailTopology: []v1alpha2.RailTopology{rail},
			},
		}
		settings := map[string]string{"pmd-sleep-max": "200"}
		pool := r.generateSRIOVNetworkPoolConfig(ctx, rpc, settings)
		pool.Labels = map[string]string{labelOwnerName: rpc.Name}
		Expect(directClient.Create(ctx, pool)).To(Succeed())
		Expect(r.reconcileRailTopology(ctx, rpc, rail, host)).To(Succeed())

		// A removed rail belonged to a different host. Delete its shared
		// resources without running any OVS command on this worker.
		r.exec = spxexec.NewMockAPI(gomock.NewController(GinkgoT()))
		previous := rpc.DeepCopy()
		previous.Spec.NodeSelector = map[string]string{"previous": poolLabelValue}
		removed := v1alpha2.RailTopology{Name: "removed", MTU: 9000, NicSelector: v1alpha2.NicSelector{PfNames: []string{"pf1", "pf2"}}}
		Expect(r.reconcileRailTopology(ctx, previous, removed, host)).To(Succeed())

		rpc.Spec.NodeSelector = map[string]string{"other-pool": poolLabelValue}
		Expect(r.doReconcile(ctx, rpc)).To(Succeed())
		err := directClient.Get(ctx, types.NamespacedName{Name: removed.Name, Namespace: testNS}, &sriovv1.SriovNetworkNodePolicy{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		Expect(directClient.Get(ctx, client.ObjectKeyFromObject(rpc), pool)).To(Succeed())
		Expect(pool.Spec.NodeSelector.MatchLabels).To(Equal(rpc.Spec.NodeSelector))
		Expect(pool.Spec.OvsHardwareOffloadConfig.OvsConfig).To(Equal(settings))
		policy := &sriovv1.SriovNetworkNodePolicy{}
		Expect(directClient.Get(ctx, types.NamespacedName{Name: rail.Name, Namespace: testNS}, policy)).To(Succeed())
		Expect(policy.Spec.NodeSelector).To(Equal(rpc.Spec.NodeSelector))

		// The temporary key must be pruned when normal server-side apply resumes.
		rpc.Spec.NodeSelector = map[string]string{"spectrumx-pool": poolLabelValue}
		Expect(r.reconcileRailTopology(ctx, rpc, rail, host)).To(Succeed())
		restored := &sriovv1.SriovNetworkNodePolicy{}
		Expect(directClient.Get(ctx, client.ObjectKeyFromObject(policy), restored)).To(Succeed())
		Expect(restored.Spec.NodeSelector).To(Equal(rpc.Spec.NodeSelector))
	})

	It("cleans a former worker even when the new worker has already deleted the old policies", func() {
		host := planTestHost(ctx)
		const uid = "pool-uid"
		newWorker := NewSpectrumXRailPoolConfigHostFlowsReconciler(directClient, scheme.Scheme, spxexec.NewMockAPI(gomock.NewController(GinkgoT())), nil, remoteNodeName)
		remote := &corev1.Node{}
		Expect(directClient.Get(ctx, types.NamespacedName{Name: remoteNodeName}, remote)).To(Succeed())
		remote.Labels["moved"] = poolLabelValue
		Expect(directClient.Update(ctx, remote)).To(Succeed())
		removed := v1alpha2.RailTopology{Name: "old", MTU: 9000, NicSelector: v1alpha2.NicSelector{PfNames: []string{"pf0", "pf1"}}}
		rpc := &v1alpha2.SpectrumXRailPoolConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: testNS, UID: uid, Finalizers: []string{finalizerName}},
			Spec: v1alpha2.SpectrumXRailPoolConfigSpec{
				NodeSelector: map[string]string{"spectrumx-pool": poolLabelValue}, DMSPlanParamsRef: "plan",
				NumVfs: 2, RailTopology: []v1alpha2.RailTopology{removed},
			},
			Status: v1alpha2.SpectrumXRailPoolConfigStatus{NodeStates: []v1alpha2.NodeState{{Name: localNodeName, State: v1alpha2.SyncStatusSucceeded, ObservedGeneration: 1}}},
		}
		Expect(newWorker.reconcileRailTopology(ctx, rpc, removed, host)).To(Succeed())
		rpc.Spec.NodeSelector = map[string]string{"moved": poolLabelValue}
		rpc.Spec.RailTopology[0].Name = "new"
		Expect(newWorker.deleteRemovedRailTopologies(ctx, rpc)).To(Succeed())
		err := directClient.Get(ctx, types.NamespacedName{Name: "old", Namespace: testNS}, &sriovv1.SriovNetworkNodePolicy{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue())

		// Start a new reconciler on the former worker with only its local OVS state.
		ovs := spxexec.NewMockAPI(gomock.NewController(GinkgoT()))
		oldWorker := NewSpectrumXRailPoolConfigHostFlowsReconciler(directClient, scheme.Scheme, ovs, nil, localNodeName)
		oldWorker.hostRoot = GinkgoT().TempDir()
		path := filepath.Join(oldWorker.hostRoot, xplaneRuntimeDir, "plans", uid, "xplane.toml")
		Expect(writeXplaneConfig(path, []byte("old topology"))).To(Succeed())
		ovs.EXPECT().Execute("ovs-vsctl --bare --columns=name find Bridge external_ids:spectrum-x-pool=pool-uid").Return("br-rail-old", nil)
		ovs.EXPECT().Execute("ovs-vsctl --bare --columns=name find Interface external_ids:spectrum-x-pool=pool-uid external_ids:xplane-group-id=old").Return("pf0\n\npf1\n\npatch-xplane-to-br-rail-old", nil)
		ovs.EXPECT().Execute(gomock.Any()).DoAndReturn(func(command string) (string, error) {
			Expect(command).To(ContainSubstring("del-port br-xplane pf0"))
			Expect(command).To(ContainSubstring("del-port br-xplane pf1"))
			Expect(command).To(ContainSubstring("del-port br-xplane patch-xplane-to-br-rail-old"))
			Expect(command).To(ContainSubstring("del-br br-rail-old"))
			return "[internal]\ninternal", nil
		})
		ovs.EXPECT().Execute("ovs-vsctl --timeout=5 -- --id=@local get Port br-xplane -- wait-until Bridge br-xplane ports=@local -- del-br br-xplane").Return("", nil)
		Expect(oldWorker.doReconcile(ctx, rpc)).To(Succeed())
		_, err = os.Stat(path)
		Expect(os.IsNotExist(err)).To(BeTrue())
	})

	It("caches only local SriovNetworkNodeState and own Pod while retaining trimmed cluster-wide Node labels", func() {
		ownPod := types.NamespacedName{Namespace: testNS, Name: "flowcontroller-local"}
		for _, pod := range []*corev1.Pod{
			{
				ObjectMeta: metav1.ObjectMeta{Name: ownPod.Name, Namespace: testNS},
				Spec: corev1.PodSpec{
					NodeName:   localNodeName,
					Containers: []corev1.Container{{Name: "c", Image: "example.com/c:1"}},
				},
			},
			{
				ObjectMeta: metav1.ObjectMeta{Name: "other-pod-same-ns", Namespace: testNS},
				Spec: corev1.PodSpec{
					NodeName:   localNodeName,
					Containers: []corev1.Container{{Name: "c", Image: "example.com/c:1"}},
				},
			},
			{
				ObjectMeta: metav1.ObjectMeta{Name: "tenant-pod-other-ns", Namespace: otherNS},
				Spec: corev1.PodSpec{
					NodeName:   localNodeName,
					Containers: []corev1.Container{{Name: "c", Image: "example.com/c:1"}},
				},
			},
			{
				ObjectMeta: metav1.ObjectMeta{Name: ownPod.Name, Namespace: otherNS},
				Spec: corev1.PodSpec{
					NodeName:   remoteNodeName,
					Containers: []corev1.Container{{Name: "c", Image: "example.com/c:1"}},
				},
			},
		} {
			Expect(directClient.Create(ctx, pod)).To(Succeed())
		}

		for _, nodeName := range []string{localNodeName, remoteNodeName} {
			nsObj := &sriovv1.SriovNetworkNodeState{
				ObjectMeta: metav1.ObjectMeta{Name: nodeName, Namespace: testNS},
			}
			Expect(directClient.Create(ctx, nsObj)).To(Succeed())
		}

		mgr := newScopedTestManager(localNodeName, ownPod)
		stopMgr := startScopedTestManager(ctx, mgr)
		defer stopMgr()

		cachedClient := mgr.GetClient()

		Eventually(func(g Gomega) {
			states := &sriovv1.SriovNetworkNodeStateList{}
			g.Expect(cachedClient.List(ctx, states, client.InNamespace(testNS))).To(Succeed())
			g.Expect(states.Items).To(HaveLen(1))
			g.Expect(states.Items[0].Name).To(Equal(localNodeName))
		}, 5*time.Second, 50*time.Millisecond).Should(Succeed())

		err := cachedClient.Get(ctx, types.NamespacedName{Namespace: testNS, Name: remoteNodeName}, &sriovv1.SriovNetworkNodeState{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue())

		pods := &corev1.PodList{}
		Expect(cachedClient.List(ctx, pods, client.InNamespace(testNS))).To(Succeed())
		Expect(pods.Items).To(HaveLen(1))
		Expect(pods.Items[0].Name).To(Equal(ownPod.Name))
		Expect(cachedClient.List(ctx, &corev1.PodList{}, client.InNamespace(otherNS))).NotTo(Succeed())

		matchingNodes := &corev1.NodeList{}
		Expect(cachedClient.List(ctx, matchingNodes, client.MatchingLabels{"spectrumx-pool": poolLabelValue})).To(Succeed())
		Expect(matchingNodes.Items).To(HaveLen(2))
		for _, n := range matchingNodes.Items {
			Expect(n.Annotations).To(BeEmpty())
			Expect(n.ManagedFields).To(BeEmpty())
			Expect(n.Status.Images).To(BeEmpty())
		}
	})

	It("configures local X-Plane bridges with a node-scoped cache even when a peer node lacks SriovNetworkNodeState", func() {
		mockCtrl := gomock.NewController(GinkgoT())
		defer mockCtrl.Finish()

		var ovsCommands []string
		execMock := spxexec.NewMockAPI(mockCtrl)
		execMock.EXPECT().Execute(gomock.Any()).DoAndReturn(func(cmd string) (string, error) {
			ovsCommands = append(ovsCommands, cmd)
			return "", nil
		}).AnyTimes()

		parentDS := &appsv1.DaemonSet{
			ObjectMeta: metav1.ObjectMeta{Name: "spectrum-x-flowcontroller", Namespace: testNS},
			Spec: appsv1.DaemonSetSpec{
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "fc"}},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "fc"}},
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "fc", Image: "example.com/fc:1"}}},
				},
			},
		}
		Expect(directClient.Create(ctx, parentDS)).To(Succeed())

		isController := true
		ownPodObj := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "flowcontroller-local",
				Namespace: testNS,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: appsv1.SchemeGroupVersion.String(),
					Kind:       DaemonSet,
					Name:       parentDS.Name,
					UID:        parentDS.UID,
					Controller: &isController,
				}},
			},
			Spec: corev1.PodSpec{
				NodeName:   localNodeName,
				Containers: []corev1.Container{{Name: "fc", Image: "example.com/fc:1"}},
			},
		}
		Expect(directClient.Create(ctx, ownPodObj)).To(Succeed())

		localState := &sriovv1.SriovNetworkNodeState{
			ObjectMeta: metav1.ObjectMeta{Name: localNodeName, Namespace: testNS},
		}
		Expect(directClient.Create(ctx, localState)).To(Succeed())
		localState.Status.SyncStatus = "InProgress"
		localState.Status.Interfaces = []sriovv1.InterfaceExt{
			{Name: "pf0", PciAddress: "0000:01:00.0", EswitchMode: sriovv1.ESwithModeSwitchDev},
			{Name: "pf1", PciAddress: "0000:01:00.1", EswitchMode: sriovv1.ESwithModeSwitchDev},
		}
		Expect(directClient.Status().Update(ctx, localState)).To(Succeed())

		ownPodKey := client.ObjectKeyFromObject(ownPodObj)
		mgr := newScopedTestManager(localNodeName, ownPodKey)
		stopMgr := startScopedTestManager(ctx, mgr)
		defer stopMgr()

		Eventually(func(g Gomega) {
			got := &sriovv1.SriovNetworkNodeState{}
			g.Expect(mgr.GetClient().Get(ctx, types.NamespacedName{Namespace: testNS, Name: localNodeName}, got)).To(Succeed())
			g.Expect(got.Status.SyncStatus).To(Equal("InProgress"))
		}, 5*time.Second, 50*time.Millisecond).Should(Succeed())

		reconciler := NewSpectrumXRailPoolConfigHostFlowsReconciler(
			mgr.GetClient(), mgr.GetScheme(), execMock, nil, localNodeName,
		)
		reconciler.ownPod = ownPodKey
		reconciler.hostRoot = GinkgoT().TempDir()

		rt := v1alpha2.RailTopology{
			Name:        "rail-multi",
			MTU:         9000,
			NicSelector: v1alpha2.NicSelector{PfNames: []string{"pf0", "pf1"}},
		}
		rpc := &v1alpha2.SpectrumXRailPoolConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "pool-multi", Namespace: testNS, UID: "pool-uid"},
			Spec: v1alpha2.SpectrumXRailPoolConfigSpec{
				NodeSelector: map[string]string{"spectrumx-pool": poolLabelValue},
				NumVfs:       2,
				RailTopology: []v1alpha2.RailTopology{rt},
			},
		}

		// On reboot SR-IOV can still report interfaces from the previous boot.
		rpc.Spec.DMSPlanParamsRef = "plan"
		reconciler.nicMode = func(pci string) string {
			if pci == "0000:01:00.0" {
				return sriovv1.ESwithModeSwitchDev
			}
			return sriovv1.ESwithModeLegacy
		}
		ready, err := reconciler.configureXPlane(ctx, rpc, &rt)
		Expect(err).NotTo(HaveOccurred())
		Expect(ready).To(BeFalse())
		Expect(ovsCommands).To(BeEmpty())
		localState.Status.SyncStatus = "Succeeded"
		Expect(directClient.Status().Update(ctx, localState)).To(Succeed())
		Eventually(func(g Gomega) {
			state := &sriovv1.SriovNetworkNodeState{}
			g.Expect(mgr.GetClient().Get(ctx, client.ObjectKeyFromObject(localState), state)).To(Succeed())
			g.Expect(state.Status.SyncStatus).To(Equal("Succeeded"))
		}, 5*time.Second, 50*time.Millisecond).Should(Succeed())
		ready, err = reconciler.configureXPlane(ctx, rpc, &rt)
		Expect(err).To(MatchError(ContainSubstring("cannot confirm live switchdev mode for PF pf1")))
		Expect(ready).To(BeFalse())
		Expect(ovsCommands).To(BeEmpty())

		// A peer without a cached SriovNetworkNodeState must not block local bridges.
		reconciler.nicMode = func(string) string { return sriovv1.ESwithModeSwitchDev }
		ready, err = reconciler.configureXPlane(ctx, rpc, &rt)
		Expect(err).NotTo(HaveOccurred())
		Expect(ready).To(BeTrue())
		Expect(ovsCommands).NotTo(BeEmpty())
	})

	It("reconciles two node-scoped managers to Succeeded without status-update storms and cleans up on delete", func() {
		for _, nodeName := range []string{localNodeName, remoteNodeName} {
			nsObj := &sriovv1.SriovNetworkNodeState{
				ObjectMeta: metav1.ObjectMeta{
					Name:      nodeName,
					Namespace: testNS,
				},
				Spec: sriovv1.SriovNetworkNodeStateSpec{
					Interfaces: sriovv1.Interfaces{{Name: "pf0", NumVfs: 2}},
				},
			}
			Expect(directClient.Create(ctx, nsObj)).To(Succeed())
			nsObj.Status.SyncStatus = string(v1alpha2.SyncStatusSucceeded)
			Expect(directClient.Status().Update(ctx, nsObj)).To(Succeed())
		}

		var localPoolConfigPatches atomic.Int32
		mgrLocal := newScopedTestManager(localNodeName, types.NamespacedName{Namespace: testNS, Name: "fc-local"})
		countingLocalClient := &poolConfigPatchCounterClient{
			Client:  mgrLocal.GetClient(),
			patches: &localPoolConfigPatches,
		}
		recLocal := NewSpectrumXRailPoolConfigHostFlowsReconciler(
			countingLocalClient, mgrLocal.GetScheme(), nil, nil, localNodeName,
		)
		Expect(recLocal.SetupWithManager(mgrLocal, localNodeName, make(chan event.GenericEvent))).To(Succeed())
		stopLocal := startScopedTestManager(ctx, mgrLocal)
		defer stopLocal()

		mgrRemote := newScopedTestManager(remoteNodeName, types.NamespacedName{Namespace: testNS, Name: "fc-remote"})
		recRemote := NewSpectrumXRailPoolConfigHostFlowsReconciler(
			mgrRemote.GetClient(), mgrRemote.GetScheme(), nil, nil, remoteNodeName,
		)
		Expect(recRemote.SetupWithManager(mgrRemote, remoteNodeName, make(chan event.GenericEvent))).To(Succeed())
		stopRemote := startScopedTestManager(ctx, mgrRemote)
		defer stopRemote()

		rpc := &v1alpha2.SpectrumXRailPoolConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "pool-e2e", Namespace: testNS},
			Spec: v1alpha2.SpectrumXRailPoolConfigSpec{
				NodeSelector: map[string]string{"spectrumx-pool": poolLabelValue},
				NumVfs:       2,
				RailTopology: []v1alpha2.RailTopology{{
					Name:        "rail-0",
					MTU:         9000,
					NicSelector: v1alpha2.NicSelector{PfNames: []string{"pf0"}},
				}},
			},
		}
		Expect(directClient.Create(ctx, rpc)).To(Succeed())

		Eventually(func(g Gomega) {
			got := &v1alpha2.SpectrumXRailPoolConfig{}
			g.Expect(directClient.Get(ctx, client.ObjectKeyFromObject(rpc), got)).To(Succeed())
			g.Expect(got.Finalizers).To(ContainElement(finalizerName))
			g.Expect(got.Status.SyncStatus).To(Equal(v1alpha2.SyncStatusSucceeded))
			sLocal, err := state.GetNodeState(got.Status.NodeStates, localNodeName)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(sLocal.State).To(Equal(v1alpha2.SyncStatusSucceeded))
			sRemote, err := state.GetNodeState(got.Status.NodeStates, remoteNodeName)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(sRemote.State).To(Equal(v1alpha2.SyncStatusSucceeded))
		}, 10*time.Second, 50*time.Millisecond).Should(Succeed())

		baselinePatches := localPoolConfigPatches.Load()
		Expect(baselinePatches).To(BeNumerically(">=", 1))

		// Mutate remote node status directly on the status subresource; local reconciler must not re-run.
		latest := &v1alpha2.SpectrumXRailPoolConfig{}
		Expect(directClient.Get(ctx, client.ObjectKeyFromObject(rpc), latest)).To(Succeed())
		statusUpdate := latest.DeepCopy()
		for i := range statusUpdate.Status.NodeStates {
			if statusUpdate.Status.NodeStates[i].Name == remoteNodeName {
				statusUpdate.Status.NodeStates[i].Message = "peer status heartbeat"
			}
		}
		Expect(directClient.Status().Update(ctx, statusUpdate)).To(Succeed())

		Consistently(func() int32 {
			return localPoolConfigPatches.Load()
		}, 300*time.Millisecond, 50*time.Millisecond).Should(Equal(baselinePatches))

		// A peer's late suspension must requeue the owning pool, even when
		// neither the selector nor the local node's labels change again.
		ds := &appsv1.DaemonSet{
			ObjectMeta: metav1.ObjectMeta{Name: "xplane-ds", Namespace: testNS},
			Spec: appsv1.DaemonSetSpec{
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "xplane"}},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "xplane"}},
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "xplane", Image: "example.com/xplane:test"}}},
				},
			},
		}
		Expect(controllerutil.SetControllerReference(latest, ds, scheme.Scheme)).To(Succeed())
		Expect(directClient.Create(ctx, ds)).To(Succeed())
		Consistently(localPoolConfigPatches.Load, 300*time.Millisecond).Should(Equal(baselinePatches))
		ds.Spec.Template.Spec.Affinity = noXPlaneNodes.DeepCopy()
		Expect(directClient.Update(ctx, ds)).To(Succeed())
		Eventually(localPoolConfigPatches.Load, 5*time.Second).Should(BeNumerically(">", baselinePatches))

		Expect(directClient.Delete(ctx, latest)).To(Succeed())
		Eventually(func() bool {
			err := directClient.Get(ctx, client.ObjectKeyFromObject(rpc), &v1alpha2.SpectrumXRailPoolConfig{})
			return apierrors.IsNotFound(err)
		}, 10*time.Second, 50*time.Millisecond).Should(BeTrue())
	})
})
