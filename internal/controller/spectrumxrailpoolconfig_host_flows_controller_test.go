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
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/Mellanox/spectrum-x-operator/api/v1alpha2"
	"github.com/Mellanox/spectrum-x-operator/pkg/exec"
	"github.com/Mellanox/spectrum-x-operator/pkg/state"
	gomock "github.com/golang/mock/gomock"
	sriovv1 "github.com/k8snetworkplumbingwg/sriov-network-operator/api/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	rpcName  = "test-rpc"
	snnpName = "test-snnp"
)

// This block uses the controller-runtime fake client instead of the envtest k8sClient.
// Previous tests create a lot of namespaces and other resources that might be deleted but not yet garbage collected.
// Because the node lister interacts with cluster-scoped objects, it might be affected by these resources.
// There is unfortunately no easy way to clean up these resources, so we use the fake client instead.
var _ = Describe("nodeRailLister", func() {
	const (
		nodeName = "test-node"
		nsName   = "test-ns"
	)

	var (
		nodeRailLister *nodeRailLister
		fakeClient     client.Client
	)

	BeforeEach(func() {
		ns := v1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: nsName},
		}

		fakeClient = fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(&ns).Build()
		nodeRailLister = NewNodeRailLister(fakeClient, nodeName)
	})

	It("should return nothing if the node is not found", func() {
		requests := nodeRailLister.ListRailPoolConfigsForNode(ctx, nil)
		Expect(requests).To(BeEmpty())
	})

	It("should return nothing if there is no SpectrumXRailPoolConfig", func() {
		node := v1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: nodeName,
			},
		}

		Expect(fakeClient.Create(ctx, &node)).Should(Succeed())

		requests := nodeRailLister.ListRailPoolConfigsForNode(ctx, nil)
		Expect(requests).To(BeEmpty())
	})

	It("should return nothing if no SriovNetworkNodePolicy is found for the SpectrumXRailPoolConfig", func() {
		node := v1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: nodeName},
		}

		rpc := v1alpha2.SpectrumXRailPoolConfig{
			ObjectMeta: metav1.ObjectMeta{
				Name:      rpcName,
				Namespace: nsName,
			},
			Spec: v1alpha2.SpectrumXRailPoolConfigSpec{
				RailTopology: []v1alpha2.RailTopology{{
					Name: snnpName,
					NicSelector: v1alpha2.NicSelector{
						PfNames: []string{"test-pf"},
					},
				}},
			},
		}

		Expect(fakeClient.Create(ctx, &node)).Should(Succeed())
		Expect(fakeClient.Create(ctx, &rpc)).Should(Succeed())

		requests := nodeRailLister.ListRailPoolConfigsForNode(ctx, nil)
		Expect(requests).To(BeEmpty())
	})

	It("should return one SpectrumXRailPoolConfig", func() {
		node := &v1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: nodeName,
				Labels: map[string]string{
					"this selector": "should match",
				},
			},
		}

		const (
			rpcName0  = rpcName + "0"
			rpcName1  = rpcName + "1"
			snnpName0 = snnpName + "0"
			snnpName1 = snnpName + "1"
		)

		rpc0 := &v1alpha2.SpectrumXRailPoolConfig{
			ObjectMeta: metav1.ObjectMeta{
				Name:      rpcName0,
				Namespace: nsName,
			},
			Spec: v1alpha2.SpectrumXRailPoolConfigSpec{
				RailTopology: []v1alpha2.RailTopology{{
					Name: snnpName0,
					NicSelector: v1alpha2.NicSelector{
						PfNames: []string{""},
					},
				}},
			},
		}

		rpc1 := &v1alpha2.SpectrumXRailPoolConfig{
			ObjectMeta: metav1.ObjectMeta{
				Name:      rpcName1,
				Namespace: nsName,
			},
			Spec: v1alpha2.SpectrumXRailPoolConfigSpec{
				RailTopology: []v1alpha2.RailTopology{{
					Name: snnpName1,
					NicSelector: v1alpha2.NicSelector{
						PfNames: []string{""},
					},
				}},
			},
		}

		snnp0 := &sriovv1.SriovNetworkNodePolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:      snnpName0,
				Namespace: nsName,
			},
			Spec: sriovv1.SriovNetworkNodePolicySpec{
				NicSelector: sriovv1.SriovNetworkNicSelector{
					PfNames: []string{""},
				},
				NodeSelector: map[string]string{"this selector": "should match"},
			},
		}

		snnp1 := &sriovv1.SriovNetworkNodePolicy{
			ObjectMeta: metav1.ObjectMeta{
				Name:      snnpName1,
				Namespace: nsName,
			},
			Spec: sriovv1.SriovNetworkNodePolicySpec{
				NicSelector: sriovv1.SriovNetworkNicSelector{
					PfNames: []string{""},
				},
				NodeSelector: map[string]string{"this selector": "should not match"},
			},
		}

		for _, obj := range []client.Object{node, rpc0, rpc1, snnp0, snnp1} {
			Expect(fakeClient.Create(ctx, obj)).Should(Succeed())
		}

		requests := nodeRailLister.ListRailPoolConfigsForNode(ctx, nil)
		Expect(requests).To(ConsistOf(reconcile.Request{NamespacedName: types.NamespacedName{Namespace: nsName, Name: rpcName0}}))
	})
})

var _ = Describe("SpectrumXRailPoolConfigHostFlowsReconciler status", func() {
	const (
		localNodeName  = "test-node-a"
		remoteNodeName = "test-node-b"
		nsName         = "test-ns"
	)

	var (
		fakeClient client.Client
		reconciler *SpectrumXRailPoolConfigHostFlowsReconciler
	)

	newSelectedNode := func(name string) *v1.Node {
		return &v1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: name,
				Labels: map[string]string{
					"pool": "spectrum-x",
				},
			},
		}
	}

	newUnselectedNode := func(name string) *v1.Node {
		return &v1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: name,
				Labels: map[string]string{
					"pool": "other",
				},
			},
		}
	}

	newRailPoolConfig := func() *v1alpha2.SpectrumXRailPoolConfig {
		return &v1alpha2.SpectrumXRailPoolConfig{
			ObjectMeta: metav1.ObjectMeta{
				Name:       rpcName,
				Namespace:  nsName,
				Generation: 1,
				Finalizers: []string{finalizerName},
			},
			Spec: v1alpha2.SpectrumXRailPoolConfigSpec{
				NodeSelector: map[string]string{"pool": "spectrum-x"},
				NumVfs:       1,
			},
			Status: v1alpha2.SpectrumXRailPoolConfigStatus{
				SyncStatus:         v1alpha2.SyncStatusSucceeded,
				ObservedGeneration: 1,
				NodeStates: []v1alpha2.NodeState{
					{
						Name:               remoteNodeName,
						State:              v1alpha2.SyncStatusSucceeded,
						ObservedGeneration: 1,
					},
				},
			},
		}
	}

	newReconciler := func(objects ...client.Object) *SpectrumXRailPoolConfigHostFlowsReconciler {
		fakeClient = fake.NewClientBuilder().
			WithScheme(scheme.Scheme).
			WithStatusSubresource(&v1alpha2.SpectrumXRailPoolConfig{}).
			WithObjects(objects...).
			Build()
		return NewSpectrumXRailPoolConfigHostFlowsReconciler(fakeClient, scheme.Scheme, nil, nil, localNodeName)
	}

	It("does not skip a selected local node missing current node state when the global status already succeeded", func() {
		rpc := newRailPoolConfig()
		reconciler = newReconciler(
			&v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nsName}},
			newSelectedNode(localNodeName),
			newSelectedNode(remoteNodeName),
			rpc,
		)

		err := reconciler.doReconcile(ctx, rpc)
		Expect(err).To(MatchError(ContainSubstring("expected one or more rail topologies to be specified")))

		updated := &v1alpha2.SpectrumXRailPoolConfig{}
		Expect(fakeClient.Get(ctx, types.NamespacedName{Namespace: nsName, Name: rpcName}, updated)).To(Succeed())
		localState, err := state.GetNodeState(updated.Status.NodeStates, localNodeName)
		Expect(err).NotTo(HaveOccurred())
		Expect(localState.State).To(Equal(v1alpha2.SyncStatusFailed))
		Expect(localState.Message).To(ContainSubstring("expected one or more rail topologies to be specified"))
	})

	It("does not skip host reconciliation when selected local node state already succeeded", func() {
		rpc := newRailPoolConfig()
		rpc.Status.NodeStates = append(rpc.Status.NodeStates, v1alpha2.NodeState{
			Name:               localNodeName,
			State:              v1alpha2.SyncStatusSucceeded,
			ObservedGeneration: rpc.Generation,
		})
		reconciler = newReconciler(
			&v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nsName}},
			newSelectedNode(localNodeName),
			newSelectedNode(remoteNodeName),
			rpc,
		)

		err := reconciler.doReconcile(ctx, rpc)
		Expect(err).To(MatchError(ContainSubstring("expected one or more rail topologies to be specified")))
	})

	It("keeps aggregate status in progress until every selected node reports current success", func() {
		rpc := newRailPoolConfig()
		rpc.Status.SyncStatus = v1alpha2.SyncStatusInProgress
		rpc.Status.NodeStates = []v1alpha2.NodeState{
			{
				Name:               localNodeName,
				State:              v1alpha2.SyncStatusSucceeded,
				ObservedGeneration: 1,
			},
		}
		reconciler = newReconciler(
			&v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nsName}},
			newSelectedNode(localNodeName),
			newSelectedNode(remoteNodeName),
			rpc,
		)

		Expect(reconciler.patchSyncStatus(ctx, rpc, v1alpha2.SyncStatusSucceeded)).To(Succeed())

		updated := &v1alpha2.SpectrumXRailPoolConfig{}
		Expect(fakeClient.Get(ctx, types.NamespacedName{Namespace: nsName, Name: rpcName}, updated)).To(Succeed())
		Expect(updated.Status.SyncStatus).To(Equal(v1alpha2.SyncStatusInProgress))
	})

	It("sets aggregate status to failed when the local selected node reports current failure", func() {
		rpc := newRailPoolConfig()
		rpc.Status.SyncStatus = v1alpha2.SyncStatusInProgress
		reconciler = newReconciler(
			&v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nsName}},
			newSelectedNode(localNodeName),
			newSelectedNode(remoteNodeName),
			rpc,
		)

		Expect(reconciler.patchSyncStatus(ctx, rpc, v1alpha2.SyncStatusFailed)).To(Succeed())

		updated := &v1alpha2.SpectrumXRailPoolConfig{}
		Expect(fakeClient.Get(ctx, types.NamespacedName{Namespace: nsName, Name: rpcName}, updated)).To(Succeed())
		Expect(updated.Status.SyncStatus).To(Equal(v1alpha2.SyncStatusFailed))
	})

	It("does not advance local observed generation when a newer CR generation appears during status patching", func() {
		staleRPC := newRailPoolConfig()
		staleRPC.Status.NodeStates = []v1alpha2.NodeState{
			{
				Name:               localNodeName,
				State:              v1alpha2.SyncStatusSucceeded,
				ObservedGeneration: staleRPC.Generation,
			},
		}
		latestRPC := staleRPC.DeepCopy()
		latestRPC.Generation = staleRPC.Generation + 1
		reconciler = newReconciler(
			&v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nsName}},
			newSelectedNode(localNodeName),
			newSelectedNode(remoteNodeName),
			latestRPC,
		)

		err := reconciler.patchSyncStatus(ctx, staleRPC, v1alpha2.SyncStatusSucceeded)
		Expect(apierrors.IsConflict(err)).To(BeTrue())

		updated := &v1alpha2.SpectrumXRailPoolConfig{}
		Expect(fakeClient.Get(ctx, types.NamespacedName{Namespace: nsName, Name: rpcName}, updated)).To(Succeed())
		localState, err := state.GetNodeState(updated.Status.NodeStates, localNodeName)
		Expect(err).NotTo(HaveOccurred())
		Expect(localState.ObservedGeneration).To(Equal(staleRPC.Generation))
	})

	It("does not add local node state when an unselected node observes a reconcile error", func() {
		rpc := newRailPoolConfig()
		rpc.Status.SyncStatus = v1alpha2.SyncStatusInProgress
		rpc.Status.NodeStates = nil
		reconciler = newReconciler(
			&v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nsName}},
			newUnselectedNode(localNodeName),
			newSelectedNode(remoteNodeName),
			rpc,
		)

		err := reconciler.doReconcile(ctx, rpc)
		Expect(err).To(MatchError(ContainSubstring("expected one or more rail topologies to be specified")))

		updated := &v1alpha2.SpectrumXRailPoolConfig{}
		Expect(fakeClient.Get(ctx, types.NamespacedName{Namespace: nsName, Name: rpcName}, updated)).To(Succeed())
		Expect(updated.Status.NodeStates).To(BeEmpty())
	})
})

var _ = Describe("reconcileRailTopology SriovNetworkNodePolicy numVfs", func() {
	const (
		nsName   = "test-ns-numvfs"
		railName = "rail-0"
	)

	var (
		fakeClient client.Client
		reconciler *SpectrumXRailPoolConfigHostFlowsReconciler
	)

	BeforeEach(func() {
		fakeClient = fake.NewClientBuilder().
			WithScheme(scheme.Scheme).
			WithObjects(&v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nsName}}).
			Build()
		reconciler = NewSpectrumXRailPoolConfigHostFlowsReconciler(fakeClient, scheme.Scheme, nil, nil, "test-node")
		reconciler.hostRoot = GinkgoT().TempDir()
	})

	It("sets primary policy NumVfs from spec and secondary to 1 for multi-PF rails", func() {
		const wantNumVfs = 2
		rpc := &v1alpha2.SpectrumXRailPoolConfig{
			ObjectMeta: metav1.ObjectMeta{Name: rpcName, Namespace: nsName},
			Spec: v1alpha2.SpectrumXRailPoolConfigSpec{
				NumVfs: wantNumVfs,
				RailTopology: []v1alpha2.RailTopology{{
					Name: railName,
					MTU:  9000,
					NicSelector: v1alpha2.NicSelector{
						PfNames: []string{"pf0", "pf1"},
					},
				}},
			},
		}

		Expect(reconciler.reconcileRailTopology(ctx, rpc, rpc.Spec.RailTopology[0], nil)).To(Succeed())

		primary := &sriovv1.SriovNetworkNodePolicy{}
		Expect(fakeClient.Get(ctx, types.NamespacedName{Namespace: nsName, Name: railName}, primary)).To(Succeed())
		Expect(primary.Spec.NumVfs).To(Equal(wantNumVfs))
		Expect(primary.Spec.NicSelector.PfNames).To(Equal([]string{"pf0"}))

		secondary := &sriovv1.SriovNetworkNodePolicy{}
		Expect(fakeClient.Get(ctx, types.NamespacedName{Namespace: nsName, Name: railName + unusedPolicySuffix}, secondary)).To(Succeed())
		Expect(secondary.Spec.NumVfs).To(Equal(1))
		Expect(secondary.Spec.NicSelector.PfNames).To(Equal([]string{"pf1"}))
	})

	It("sets primary policy NumVfs from spec for single-PF rails", func() {
		const wantNumVfs = 4
		rpc := &v1alpha2.SpectrumXRailPoolConfig{
			ObjectMeta: metav1.ObjectMeta{Name: rpcName, Namespace: nsName},
			Spec: v1alpha2.SpectrumXRailPoolConfigSpec{
				NumVfs: wantNumVfs,
				RailTopology: []v1alpha2.RailTopology{{
					Name: railName,
					MTU:  9000,
					NicSelector: v1alpha2.NicSelector{
						PfNames: []string{"pf0"},
					},
				}},
			},
		}

		Expect(reconciler.reconcileRailTopology(ctx, rpc, rpc.Spec.RailTopology[0], nil)).To(Succeed())

		primary := &sriovv1.SriovNetworkNodePolicy{}
		Expect(fakeClient.Get(ctx, types.NamespacedName{Namespace: nsName, Name: railName}, primary)).To(Succeed())
		Expect(primary.Spec.NumVfs).To(Equal(wantNumVfs))

		secondary := &sriovv1.SriovNetworkNodePolicy{}
		err := fakeClient.Get(ctx, types.NamespacedName{Namespace: nsName, Name: railName + unusedPolicySuffix}, secondary)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})
})

var _ = Describe("xplanePFsReady", func() {
	r := &SpectrumXRailPoolConfigHostFlowsReconciler{}
	It("returns false for nil node state or empty PF list", func() {
		Expect(r.xplanePFsReady(nil, []string{"p0"}, false)).To(BeFalse())
		Expect(r.xplanePFsReady(&sriovv1.SriovNetworkNodeState{}, nil, false)).To(BeFalse())
	})

	It("returns false when a PF is missing or not in switchdev", func() {
		nodeState := &sriovv1.SriovNetworkNodeState{
			Status: sriovv1.SriovNetworkNodeStateStatus{
				Interfaces: []sriovv1.InterfaceExt{
					{Name: "p0", EswitchMode: sriovv1.ESwithModeSwitchDev},
					{Name: "p1", EswitchMode: sriovv1.ESwithModeLegacy},
				},
			},
		}
		Expect(r.xplanePFsReady(nodeState, []string{"p0", "p1"}, false)).To(BeFalse())
		Expect(r.xplanePFsReady(nodeState, []string{"p0", "p2"}, false)).To(BeFalse())
	})

	It("returns true when all requested PFs are in switchdev", func() {
		nodeState := &sriovv1.SriovNetworkNodeState{
			Status: sriovv1.SriovNetworkNodeStateStatus{
				Interfaces: []sriovv1.InterfaceExt{
					{Name: "p0", EswitchMode: sriovv1.ESwithModeSwitchDev},
					{Name: "p1", EswitchMode: sriovv1.ESwithModeSwitchDev},
				},
			},
		}
		Expect(r.xplanePFsReady(nodeState, []string{"p0", "p1"}, false)).To(BeTrue())
	})
})

var _ = Describe("generateSRIOVNetworkPoolConfig OvsConfig merge", func() {
	var reconciler *SpectrumXRailPoolConfigHostFlowsReconciler

	newRPC := func(ovsConfig map[string]string) *v1alpha2.SpectrumXRailPoolConfig {
		return &v1alpha2.SpectrumXRailPoolConfig{
			ObjectMeta: metav1.ObjectMeta{Name: rpcName, Namespace: "test-ns"},
			Spec: v1alpha2.SpectrumXRailPoolConfigSpec{
				OvsConfig: ovsConfig,
			},
		}
	}

	BeforeEach(func() {
		reconciler = NewSpectrumXRailPoolConfigHostFlowsReconciler(
			fake.NewClientBuilder().WithScheme(scheme.Scheme).Build(), scheme.Scheme, nil, nil, "")
	})

	It("applies the built-in defaults when user OvsConfig is empty", func() {
		nodePool := reconciler.generateSRIOVNetworkPoolConfig(ctx, newRPC(nil), defaultOvsConfig)
		Expect(nodePool.Spec.OvsHardwareOffloadConfig.OvsConfig).To(Equal(defaultOvsConfig))
	})

	It("adds user-supplied keys alongside the defaults", func() {
		nodePool := reconciler.generateSRIOVNetworkPoolConfig(ctx, newRPC(map[string]string{"custom-key": "custom-value"}), defaultOvsConfig)
		Expect(nodePool.Spec.OvsHardwareOffloadConfig.OvsConfig).To(HaveKeyWithValue("custom-key", "custom-value"))
		for k, v := range defaultOvsConfig {
			Expect(nodePool.Spec.OvsHardwareOffloadConfig.OvsConfig).To(HaveKeyWithValue(k, v))
		}
	})

	It("lets user-supplied keys override colliding defaults", func() {
		nodePool := reconciler.generateSRIOVNetworkPoolConfig(ctx, newRPC(map[string]string{"hw-offload": "false"}), defaultOvsConfig)
		Expect(nodePool.Spec.OvsHardwareOffloadConfig.OvsConfig).To(HaveKeyWithValue("hw-offload", "false"))
		Expect(nodePool.Spec.OvsHardwareOffloadConfig.OvsConfig).To(HaveKeyWithValue("doca-init", defaultOvsConfig["doca-init"]))
	})

	It("uses the plan instead of built-in settings and preserves explicit pool overrides", func() {
		settings := map[string]any{"pmd-sleep-max": "200", "hw-offload": "true", "hw-offload-ct-size": "0"}
		base, err := planOvsConfig(map[string]any{"ovs_other_config": settings})
		Expect(err).NotTo(HaveOccurred())
		rpc := newRPC(map[string]string{"hw-offload": "false"})
		nodePool := reconciler.generateSRIOVNetworkPoolConfig(ctx, rpc, base)
		Expect(nodePool.Spec.OvsHardwareOffloadConfig.OvsConfig).To(Equal(map[string]string{
			"pmd-sleep-max": "200", "hw-offload": "false", "hw-offload-ct-size": "0",
		}))
		Expect(base["hw-offload"]).To(Equal("true"))
	})
	It("uses defaults for legacy plans and rejects malformed plan settings", func() {
		base, err := planOvsConfig(nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(base).To(Equal(defaultOvsConfig))
		for _, invalid := range []any{nil, "invalid", map[string]any{}, map[string]any{"doca-init": true}} {
			_, err := planOvsConfig(map[string]any{"ovs_other_config": invalid})
			Expect(err).To(HaveOccurred())
		}
	})

	It("does not mutate defaultOvsConfig", func() {
		reconciler.generateSRIOVNetworkPoolConfig(ctx, newRPC(map[string]string{"hw-offload": "false", "custom-key": "v"}), defaultOvsConfig)
		Expect(defaultOvsConfig).To(Equal(map[string]string{
			"doca-init":          configValueTrue,
			"hw-offload":         configValueTrue,
			"hw-offload-ct-size": "0",
			"max-idle":           "300000",
		}))
	})
})

var _ = Describe("createXPlaneBridges ovs-vsctl failures", func() {
	var (
		execMock   *exec.MockAPI
		mockCtrl   *gomock.Controller
		reconciler *SpectrumXRailPoolConfigHostFlowsReconciler
		rt         *v1alpha2.RailTopology
		commands   []string
	)

	timeoutErr := fmt.Errorf("%w after 30s: ovs-vsctl", exec.ErrTimeout)
	genericErr := errors.New("ovs-vsctl: some failure")

	// failWhen makes Execute return err for commands containing substr, and succeed otherwise.
	failWhen := func(substr string, err error) {
		execMock.EXPECT().Execute(gomock.Any()).DoAndReturn(func(cmd string) (string, error) {
			commands = append(commands, cmd)
			if strings.Contains(cmd, substr) {
				return "", err
			}
			return "", nil
		}).AnyTimes()
	}

	BeforeEach(func() {
		mockCtrl = gomock.NewController(GinkgoT())
		execMock = exec.NewMockAPI(mockCtrl)
		commands = nil
		reconciler = NewSpectrumXRailPoolConfigHostFlowsReconciler(nil, nil, execMock, nil, "test-node")
		rt = &v1alpha2.RailTopology{
			Name:        "rail-x",
			MTU:         9000,
			NicSelector: v1alpha2.NicSelector{PfNames: []string{"pf1", "pf2"}},
		}
	})

	AfterEach(func() {
		mockCtrl.Finish()
	})

	It("returns an error when creating the xplane bridge times out", func() {
		failWhen("fail-mode=secure", timeoutErr)
		err := reconciler.createXPlaneBridges(ctx, "pool-uid", rt)
		Expect(err).To(MatchError(exec.ErrTimeout))
	})

	It("returns an error when adding an uplink port times out and stops processing", func() {
		failWhen("xplane-uplink=true", timeoutErr)
		err := reconciler.createXPlaneBridges(ctx, "pool-uid", rt)
		Expect(err).To(MatchError(exec.ErrTimeout))
		Expect(err.Error()).To(ContainSubstring("pf1"))

		uplinkCmds := 0
		for _, cmd := range commands {
			if strings.Contains(cmd, "xplane-uplink=true") {
				uplinkCmds++
			}
			Expect(cmd).NotTo(ContainSubstring("type=patch"), "patch ports must not be created after a timeout")
		}
		Expect(uplinkCmds).To(Equal(1))
	})

	It("keeps going when adding an uplink port fails with a non-timeout error", func() {
		failWhen("xplane-uplink=true", genericErr)
		Expect(reconciler.createXPlaneBridges(ctx, "pool-uid", rt)).To(Succeed())

		uplinkCmds, patchCmds := 0, 0
		for _, cmd := range commands {
			if strings.Contains(cmd, "xplane-uplink=true") {
				uplinkCmds++
			}
			if strings.Contains(cmd, "type=patch") {
				patchCmds++
			}
		}
		Expect(uplinkCmds).To(Equal(2))
		Expect(patchCmds).To(Equal(1))
	})

	It("returns an error when adding patch ports times out", func() {
		failWhen("type=patch", timeoutErr)
		err := reconciler.createXPlaneBridges(ctx, "pool-uid", rt)
		Expect(err).To(MatchError(exec.ErrTimeout))
		Expect(err.Error()).To(ContainSubstring("patch ports"))
	})

	It("does not return an error when adding patch ports fails with a non-timeout error", func() {
		failWhen("type=patch", genericErr)
		Expect(reconciler.createXPlaneBridges(ctx, "pool-uid", rt)).To(Succeed())
	})
})

var _ = Describe("plan-backed local rail cleanup", func() {
	It("invalidates the old TOML and retries only the removed group while retaining a live rail", func() {
		ovs := exec.NewMockAPI(gomock.NewController(GinkgoT()))
		r := NewSpectrumXRailPoolConfigHostFlowsReconciler(nil, nil, ovs, nil, "worker")
		r.hostRoot = GinkgoT().TempDir()
		path := filepath.Join(r.hostRoot, xplaneRuntimeDir, "plans", "pool-uid", "xplane.toml")
		Expect(writeXplaneConfig(path, []byte("old topology"))).To(Succeed())
		desired := []v1alpha2.RailTopology{{Name: "keep", NicSelector: v1alpha2.NicSelector{PfNames: []string{"pf0", "pf1"}}}}
		list := "ovs-vsctl --bare --columns=name find Bridge external_ids:spectrum-x-pool=pool-uid"
		ovs.EXPECT().Execute(list).Return("br-rail-keep\n\nbr-rail-old", nil).Times(2)
		ovs.EXPECT().Execute("ovs-vsctl --bare --columns=name find Interface external_ids:spectrum-x-pool=pool-uid external_ids:xplane-group-id=old").Return("pf2", nil).Times(2)
		attempts := 0
		ovs.EXPECT().Execute(gomock.Any()).DoAndReturn(func(command string) (string, error) {
			Expect(path).NotTo(BeAnExistingFile())
			Expect(command).To(ContainSubstring("wait-until Interface pf2 external_ids:spectrum-x-pool=pool-uid external_ids:xplane-group-id=old"))
			Expect(command).To(ContainSubstring("del-port br-xplane pf2"))
			Expect(command).To(ContainSubstring("del-br br-rail-old"))
			Expect(command).NotTo(ContainSubstring("del-br br-xplane"))
			Expect(command).NotTo(ContainSubstring("br-rail-keep"))
			attempts++
			if attempts == 1 {
				return "", exec.ErrTimeout
			}
			return "", nil
		}).Times(2)
		Expect(r.pruneXPlaneRails("pool-uid", desired)).To(MatchError(exec.ErrTimeout))
		Expect(r.pruneXPlaneRails("pool-uid", desired)).To(Succeed())

		Expect(writeXplaneConfig(path, []byte("updated topology"))).To(Succeed())
		ovs.EXPECT().Execute(list).Return("br-rail-keep", nil)
		Expect(r.pruneXPlaneRails("pool-uid", desired)).To(Succeed())
		Expect(path).To(BeAnExistingFile())
	})
})

var _ = Describe("cleanupXPlaneBridges ovs-vsctl failures", func() {
	const (
		localNodeName = "test-node"
		nsName        = "test-ns"
	)

	var (
		execMock   *exec.MockAPI
		mockCtrl   *gomock.Controller
		fakeClient client.Client
		reconciler *SpectrumXRailPoolConfigHostFlowsReconciler
		commands   []string
	)

	timeoutErr := fmt.Errorf("%w after 30s: ovs-vsctl", exec.ErrTimeout)
	genericErr := errors.New("ovs-vsctl: some failure")

	failAll := func(err error) {
		execMock.EXPECT().Execute(gomock.Any()).DoAndReturn(func(cmd string) (string, error) {
			commands = append(commands, cmd)
			return "", err
		}).AnyTimes()
	}

	BeforeEach(func() {
		mockCtrl = gomock.NewController(GinkgoT())
		execMock = exec.NewMockAPI(mockCtrl)
		commands = nil
	})

	AfterEach(func() {
		mockCtrl.Finish()
	})

	Describe("cleanupXPlaneBridges", func() {
		BeforeEach(func() {
			reconciler = NewSpectrumXRailPoolConfigHostFlowsReconciler(nil, nil, execMock, nil, localNodeName)
		})

		It("returns an error and stops when deleting a bridge times out", func() {
			failAll(timeoutErr)
			err := reconciler.cleanupXPlaneBridges(ctx, &v1alpha2.RailTopology{Name: "rail-x"})
			Expect(err).To(MatchError(exec.ErrTimeout))
			Expect(commands).To(HaveLen(1))
		})

		It("does not return an error when deleting bridges fails with a non-timeout error", func() {
			failAll(genericErr)
			Expect(reconciler.cleanupXPlaneBridges(ctx, &v1alpha2.RailTopology{Name: "rail-x"})).To(Succeed())
			Expect(commands).To(HaveLen(2))
		})
	})

	Describe("handleDeletion", func() {
		var rpc *v1alpha2.SpectrumXRailPoolConfig

		BeforeEach(func() {
			now := metav1.Now()
			rpc = &v1alpha2.SpectrumXRailPoolConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:              rpcName,
					UID:               "pool-uid",
					Namespace:         nsName,
					Generation:        1,
					Finalizers:        []string{finalizerName},
					DeletionTimestamp: &now,
				},
				Spec: v1alpha2.SpectrumXRailPoolConfigSpec{
					NodeSelector: map[string]string{"pool": "spectrum-x"},
					RailTopology: []v1alpha2.RailTopology{{
						Name:        "rail-x",
						NicSelector: v1alpha2.NicSelector{PfNames: []string{"pf1", "pf2"}},
					}},
				},
			}
			node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: localNodeName, Labels: map[string]string{"pool": "spectrum-x"}}}
			fakeClient = fake.NewClientBuilder().
				WithScheme(scheme.Scheme).
				WithStatusSubresource(&v1alpha2.SpectrumXRailPoolConfig{}).
				WithObjects(node, rpc).
				Build()
			reconciler = NewSpectrumXRailPoolConfigHostFlowsReconciler(fakeClient, scheme.Scheme, execMock, nil, localNodeName)
		})

		It("leaves other pools' bridges alone on plan deletion", func() {
			rpc.Spec.DMSPlanParamsRef = "plan"
			rpc.Status.NodeStates = []v1alpha2.NodeState{{Name: localNodeName, State: v1alpha2.SyncStatusSucceeded, ObservedGeneration: 1}}
			reconciler.hostRoot = GinkgoT().TempDir()
			ovsList := "ovs-vsctl --bare --columns=name find Bridge external_ids:spectrum-x-pool=" + string(rpc.UID)
			execMock.EXPECT().Execute(ovsList).Return("", nil)
			handled, err := reconciler.handleDeletion(ctx, rpc, GinkgoLogr)
			Expect(handled).To(BeTrue())
			Expect(err).NotTo(HaveOccurred())
		})

		It("keeps the finalizer and marks the node Failed when bridge cleanup times out", func() {
			failAll(timeoutErr)

			handled, err := reconciler.handleDeletion(ctx, rpc, GinkgoLogr)
			Expect(handled).To(BeTrue())
			Expect(err).To(MatchError(exec.ErrTimeout))

			updated := &v1alpha2.SpectrumXRailPoolConfig{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{Namespace: nsName, Name: rpcName}, updated)).To(Succeed())
			Expect(updated.Finalizers).To(ContainElement(finalizerName))
			localState, err := state.GetNodeState(updated.Status.NodeStates, localNodeName)
			Expect(err).NotTo(HaveOccurred())
			Expect(localState.State).To(Equal(v1alpha2.SyncStatusFailed))
			Expect(localState.Message).To(ContainSubstring("timed out"))
		})

		It("removes the finalizer when bridge cleanup succeeds", func() {
			failAll(nil)

			handled, err := reconciler.handleDeletion(ctx, rpc, GinkgoLogr)
			Expect(handled).To(BeTrue())
			Expect(err).NotTo(HaveOccurred())

			err = fakeClient.Get(ctx, types.NamespacedName{Namespace: nsName, Name: rpcName}, &v1alpha2.SpectrumXRailPoolConfig{})
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
		})
	})
})
