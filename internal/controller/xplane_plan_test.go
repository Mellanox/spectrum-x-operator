// Copyright 2026 NVIDIA CORPORATION & AFFILIATES
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	dmsv1 "github.com/Mellanox/dms-lib/api/v1alpha1"
	"github.com/Mellanox/dms-lib/pkg/device"
	"github.com/Mellanox/dms-lib/pkg/plan"
	"github.com/golang/mock/gomock"
	sriovv1 "github.com/k8snetworkplumbingwg/sriov-network-operator/api/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/Mellanox/spectrum-x-operator/api/v1alpha2"
	"github.com/Mellanox/spectrum-x-operator/pkg/config"
	"github.com/Mellanox/spectrum-x-operator/pkg/exec"
)

var _ = Describe("plan-sourced xplane configuration", func() {
	var (
		ns             *corev1.Namespace
		nodes          []corev1.Node
		params         *dmsv1.DMSPlanParams
		blueprint      *corev1.ConfigMap
		pool           *v1alpha2.SpectrumXRailPoolConfig
		r              *SpectrumXRailPoolConfigHostFlowsReconciler
		content        string
		operatorConfig *config.OperatorConfig
		roots          []string
	)
	BeforeEach(func() {
		schemaPath, err := filepath.Abs("testdata/dms/yang")
		Expect(err).NotTo(HaveOccurred())
		GinkgoT().Setenv("DMS_SCHEMA_PATH", schemaPath)
		ns = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "xplane-plan-"}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, ns)).To(Succeed()) })
		nodes = []corev1.Node{
			{ObjectMeta: metav1.ObjectMeta{Name: ns.Name + "-one", Labels: map[string]string{"xplane-test": ns.Name}}},
			{ObjectMeta: metav1.ObjectMeta{Name: ns.Name + "-two", Labels: map[string]string{"xplane-test": ns.Name}}},
		}
		for i := range nodes {
			Expect(k8sClient.Create(ctx, &nodes[i])).To(Succeed())
			node := nodes[i]
			DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &node))).To(Succeed()) })
		}
		content = "operational_mode = \"spx-ra\"\n[interfaces]\nmtu = 9216\n[interfaces.groups.rail0]\npfs_plane_map = { eth0 = 0 }\nvf_rep = \"patch-xplane-to-br-rail-rail0\"\n"
		data, err := os.ReadFile("testdata/dms/blueprint.yaml")
		Expect(err).NotTo(HaveOccurred())
		var doc map[string]any
		Expect(yaml.Unmarshal(data, &doc)).To(Succeed())
		template := "spcx/ra24/xplane/xplane.toml.j2"
		doc["templates"] = map[string]any{template: content}
		feature := doc["features"].(map[string]any)["family"].(map[string]any)["runtime.yaml"].(map[string]any)
		feature["steps"] = append(feature["steps"].([]any), map[string]any{"type": "service", "service_name": "spcx-doca-xplane-boot", "artifacts": []any{map[string]any{"template": template, "install_to": "/opt/mellanox/doca/services/xplane/xplane.toml"}}})
		data, err = yaml.Marshal(doc)
		Expect(err).NotTo(HaveOccurred())
		blueprint = &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "blueprint", Namespace: ns.Name}, Data: map[string]string{blueprintDataKey: string(data)}}
		Expect(k8sClient.Create(ctx, blueprint)).To(Succeed())
		params = &dmsv1.DMSPlanParams{ObjectMeta: metav1.ObjectMeta{Name: "plan", Namespace: ns.Name}, Spec: dmsv1.DMSPlanSpec{BlueprintRef: blueprint.Name, NodeSelector: map[string]string{"xplane-test": ns.Name}}}
		Expect(k8sClient.Create(ctx, params)).To(Succeed())
		pool = &v1alpha2.SpectrumXRailPoolConfig{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: ns.Name}, Spec: v1alpha2.SpectrumXRailPoolConfigSpec{NumVfs: 1, RailTopology: []v1alpha2.RailTopology{{Name: "rail0", MTU: 9216, NicSelector: v1alpha2.NicSelector{PfNames: []string{"eth0", "eth1"}}}}, DMSPlanParamsRef: params.Name, NodeSelector: map[string]string{"xplane-test": ns.Name}}}
		Expect(k8sClient.Create(ctx, pool)).To(Succeed())
		// envtest leaves namespaced objects visible to managers in later specs.
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, pool)).To(Succeed()) })
		roots = []string{GinkgoT().TempDir(), GinkgoT().TempDir()}
		parent := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Name: "flowcontroller", Namespace: ns.Name}, Spec: appsv1.DaemonSetSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "flowcontroller"}}, Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "flowcontroller"}}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "flowcontroller", Image: "example.com/controller:test"}}}}}}
		Expect(k8sClient.Create(ctx, parent)).To(Succeed())
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "flowcontroller", Namespace: ns.Name, OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "DaemonSet", Name: parent.Name, UID: parent.UID, Controller: ptr.To(true)}}}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "flowcontroller", Image: "example.com/controller:test"}}}}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		r = &SpectrumXRailPoolConfigHostFlowsReconciler{Client: k8sClient, reader: k8sClient, Scheme: scheme.Scheme, nodeName: nodes[0].Name, hostRoot: roots[0], ownPod: client.ObjectKeyFromObject(pod), discover: func(context.Context) (device.Inventory, error) { return planTestInventory(), nil }}
		operatorConfig = &config.OperatorConfig{XPlaneRepository: "example.com", XPlaneImage: "xplane", XPlaneVersion: "test"}
		workingDir, err := os.Getwd()
		Expect(err).NotTo(HaveOccurred())
		Expect(os.Chdir("../..")).To(Succeed())
		DeferCleanup(func() { Expect(os.Chdir(workingDir)).To(Succeed()) })
	})
	stage := func(index int) error {
		local := *r
		local.nodeName, local.hostRoot = nodes[index].Name, roots[index]
		if pool.Spec.DMSPlanParamsRef == "" {
			return local.deployXplane(ctx, pool, nil, operatorConfig)
		}
		host, err := local.poolHostPlan(ctx, pool)
		if err != nil {
			return err
		}
		return local.deployXplane(ctx, pool, host, operatorConfig)
	}
	fetch := func() *appsv1.DaemonSet {
		ds := &appsv1.DaemonSet{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "xplane-ds", Namespace: ns.Name}, ds)).To(Succeed())
		return ds
	}
	configPath := func(ds *appsv1.DaemonSet) string {
		for _, volume := range ds.Spec.Template.Spec.Volumes {
			if volume.Name == "xplane-config" {
				Expect(volume.HostPath).NotTo(BeNil())
				Expect(*volume.HostPath.Type).To(Equal(corev1.HostPathFile))
				return volume.HostPath.Path
			}
		}
		Fail("xplane config file volume missing")
		return ""
	}
	It("keeps the original deployment for pools without a plan", func() {
		pool.Spec.DMSPlanParamsRef = ""
		Expect(stage(0)).To(Succeed())
		ds := fetch()
		Expect(ds.Spec.Template.Spec.Containers[0].Args).NotTo(ContainElement("--config"))
		for _, volume := range ds.Spec.Template.Spec.Volumes {
			Expect(volume.Name).NotTo(Equal("xplane-config"))
		}
	})
	It("restores the original workload when the plan reference is removed", func() {
		Expect(stage(0)).To(Succeed())
		pool.Spec.DMSPlanParamsRef = ""
		Expect(stage(0)).To(Succeed())
		ds := fetch()
		Expect(ds.Spec.Template.Spec.Containers[0].Args).NotTo(ContainElement("--config"))
		for _, volume := range ds.Spec.Template.Spec.Volumes {
			Expect(volume.Name).NotTo(Equal("xplane-config"))
		}
	})
	It("delivers the selected bytes on the local host without Node writes", func() {
		Expect(stage(0)).To(Succeed())
		ds := fetch()
		path := configPath(ds)
		Expect(path).To(Equal(filepath.Join("/var/lib/spectrum-x/plans", string(pool.UID), "xplane.toml")))
		data, err := os.ReadFile(filepath.Join(roots[0], path))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(data)).To(Equal(content))
		Expect(ds.Spec.Template.Spec.Containers[0].Args).To(Equal([]string{"--config", "/var/lib/spectrum-x/xplane.toml"}))
		// The first host may update the shared DaemonSet before a peer prepares.
		_, err = os.Stat(filepath.Join(roots[1], path))
		Expect(os.IsNotExist(err)).To(BeTrue())
		Expect(stage(1)).To(Succeed())
		peer, err := os.ReadFile(filepath.Join(roots[1], path))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(peer)).To(Equal(content))
		for _, node := range nodes {
			current := &corev1.Node{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&node), current)).To(Succeed())
			Expect(current.Annotations).To(BeEmpty())
		}
		Expect(stage(0)).To(Succeed())
		Expect(fetch().ResourceVersion).To(Equal(ds.ResourceVersion))
	})
	It("moves only the owned XPlane workload off an empty pool and restores its selector", func() {
		ensureExtraSRIOVCRDsInstalled()
		Expect(stage(0)).To(Succeed())
		original := fetch()
		empty := pool.DeepCopy()
		empty.Spec.NodeSelector = map[string]string{"empty": ns.Name}
		other := empty.DeepCopy()
		other.UID = "unrelated"
		Expect(r.syncEmptyPoolSelectors(ctx, other)).To(Succeed())
		Expect(fetch().ResourceVersion).To(Equal(original.ResourceVersion))
		Expect(r.syncEmptyPoolSelectors(ctx, empty)).To(Succeed())
		Expect(fetch().Spec.Template.Spec.NodeSelector).To(Equal(empty.Spec.NodeSelector))
		Expect(fetch().Spec.Template.Spec.Affinity).To(Equal(noXPlaneNodes))
		Expect(stage(0)).To(Succeed())
		Expect(fetch().Spec.Template.Spec.NodeSelector).To(Equal(pool.Spec.NodeSelector))
		Expect(fetch().Spec.Template.Spec.Affinity).To(BeNil())
	})

	It("leaves a different pool's XPlane running on untrustedHost creation and deletion", func() {
		ensureExtraSRIOVCRDsInstalled()
		Expect(stage(0)).To(Succeed())
		original := fetch()
		legacy := &v1alpha2.SpectrumXRailPoolConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "legacy", Namespace: ns.Name, Finalizers: []string{finalizerName}},
			Spec:       *pool.Spec.DeepCopy(),
		}
		legacy.Spec.UntrustedHost = true
		legacy.Spec.DMSPlanParamsRef = "unused-plan"
		legacy.Spec.RailTopology[0].Name = "legacy-rail"
		r.exec = exec.NewMockAPI(gomock.NewController(GinkgoT()))
		Expect(k8sClient.Create(ctx, legacy)).To(Succeed())
		Expect(r.doReconcile(ctx, legacy)).To(Succeed())
		rail := types.NamespacedName{Name: "legacy-rail", Namespace: ns.Name}
		Expect(k8sClient.Get(ctx, rail, &sriovv1.SriovNetwork{})).To(Succeed())
		Expect(k8sClient.Delete(ctx, legacy)).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(legacy), legacy)).To(Succeed())
		Expect(r.doReconcile(ctx, legacy)).To(Succeed())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, rail, &sriovv1.SriovNetwork{}))).To(BeTrue())
		Expect(fetch().ResourceVersion).To(Equal(original.ResourceVersion))
	})

	DescribeTable("switches a multiplane pool to untrustedHost and back", func(planned bool) {
		ensureExtraSRIOVCRDsInstalled()
		saved := *config.FromEnv()
		*config.FromEnv() = *operatorConfig
		DeferCleanup(func() { *config.FromEnv() = saved })

		state := &sriovv1.SriovNetworkNodeState{
			ObjectMeta: metav1.ObjectMeta{Name: r.nodeName, Namespace: ns.Name},
			Spec:       sriovv1.SriovNetworkNodeStateSpec{Interfaces: sriovv1.Interfaces{{Name: "eth0", NumVfs: 1}, {Name: "eth1", NumVfs: 1}}},
		}
		Expect(k8sClient.Create(ctx, state)).To(Succeed())
		state.Status.SyncStatus = string(v1alpha2.SyncStatusSucceeded)
		state.Status.Interfaces = []sriovv1.InterfaceExt{
			{Name: "eth0", PciAddress: "0000:03:00.0", EswitchMode: sriovv1.ESwithModeSwitchDev},
			{Name: "eth1", PciAddress: "0000:03:00.1", EswitchMode: sriovv1.ESwithModeSwitchDev},
		}
		Expect(k8sClient.Status().Update(ctx, state)).To(Succeed())
		r.nicMode = func(string) string { return sriovv1.ESwithModeSwitchDev }
		ovs := exec.NewMockAPI(gomock.NewController(GinkgoT()))
		r.exec = ovs
		ovs.EXPECT().Execute(gomock.Any()).Return("", nil).AnyTimes()
		if !planned {
			pool.Spec.DMSPlanParamsRef = ""
		}
		pool.Finalizers = []string{finalizerName}
		Expect(k8sClient.Update(ctx, pool)).To(Succeed())
		key := client.ObjectKeyFromObject(pool)
		rail := types.NamespacedName{Name: "rail0", Namespace: ns.Name}
		reconcile := func() ctrl.Result {
			Expect(k8sClient.Get(ctx, key, pool)).To(Succeed())
			result, err := r.Reconcile(ctx, pool)
			Expect(err).NotTo(HaveOccurred())
			return result
		}
		Expect(reconcile()).To(BeZero())
		ds := fetch()
		network := &sriovv1.OVSNetwork{}
		Expect(k8sClient.Get(ctx, rail, network)).To(Succeed())
		network.Finalizers = []string{sriovv1.NETATTDEFFINALIZERNAME}
		Expect(k8sClient.Update(ctx, network)).To(Succeed())

		By("removing the workload and local bridges while the old network finalizes")
		socket := filepath.Join(r.hostRoot, "/var/run/openvswitch/db.sock")
		Expect(os.MkdirAll(filepath.Dir(socket), 0o750)).To(Succeed())
		Expect(os.WriteFile(socket, nil, 0o600)).To(Succeed())
		cleanup := exec.NewMockAPI(gomock.NewController(GinkgoT()))
		r.exec = cleanup
		query := "ovs-vsctl --bare --columns=name find Bridge external_ids:spectrum-x-pool=" + string(pool.UID)
		cleanup.EXPECT().Execute(query).Return("br-rail-rail0", nil)
		cleanup.EXPECT().Execute("ovs-vsctl --bare --columns=name find Interface external_ids:spectrum-x-pool="+string(pool.UID)+" external_ids:xplane-group-id=rail0").Return("eth0\neth1", nil)
		cleanup.EXPECT().Execute(gomock.Any()).DoAndReturn(func(command string) (string, error) {
			Expect(command).To(ContainSubstring("del-port br-xplane eth0"))
			Expect(command).To(ContainSubstring("del-br br-rail-rail0"))
			return "", nil
		})
		Expect(k8sClient.Get(ctx, key, pool)).To(Succeed())
		pool.Spec.UntrustedHost = true
		Expect(k8sClient.Update(ctx, pool)).To(Succeed())
		Expect(reconcile().RequeueAfter).To(BeNumerically(">", 0))
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(ds), &appsv1.DaemonSet{}))).To(BeTrue())
		if planned {
			Expect(filepath.Join(roots[0], configPath(ds))).NotTo(BeAnExistingFile())
		}
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, rail, &sriovv1.SriovNetwork{}))).To(BeTrue())
		Expect(k8sClient.Get(ctx, rail, network)).To(Succeed())
		Expect(network.DeletionTimestamp).NotTo(BeNil())
		network.Finalizers = nil
		Expect(k8sClient.Update(ctx, network)).To(Succeed())

		By("applying legacy policies and clearing previous OVS settings")
		Expect(os.Remove(socket)).To(Succeed())
		Expect(reconcile()).To(BeZero())
		Expect(k8sClient.Get(ctx, rail, &sriovv1.SriovNetwork{})).To(Succeed())
		for _, name := range []string{"rail0", "rail0-unused"} {
			policy := &sriovv1.SriovNetworkNodePolicy{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns.Name, Name: name}, policy)).To(Succeed())
			Expect(policy.Spec.EswitchMode).To(Equal(sriovv1.ESwithModeLegacy))
			Expect(policy.Spec.DevlinkParams.Params).To(BeEmpty())
		}
		pc := &sriovv1.SriovNetworkPoolConfig{}
		Expect(k8sClient.Get(ctx, key, pc)).To(Succeed())
		Expect(pc.Spec.OvsHardwareOffloadConfig.OvsConfig).To(BeEmpty())
		Expect(pc.Spec.RdmaMode).To(Equal("exclusive"))

		Expect(pool.Status.NodeStates).To(ConsistOf(HaveField("State", v1alpha2.SyncStatusInProgress)))
		for i := range state.Status.Interfaces {
			state.Status.Interfaces[i].EswitchMode = sriovv1.ESwithModeLegacy
		}
		Expect(k8sClient.Status().Update(ctx, state)).To(Succeed())
		Expect(reconcile()).To(BeZero())
		Expect(pool.Status.NodeStates).To(ConsistOf(HaveField("State", v1alpha2.SyncStatusSucceeded)))

		By("retrying cleanup on OVS restart after the worker leaves the pool")
		node := &corev1.Node{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&nodes[0]), node)).To(Succeed())
		delete(node.Labels, "xplane-test")
		Expect(k8sClient.Update(ctx, node)).To(Succeed())
		lister := NewNodeRailLister(k8sClient, r.nodeName)
		Expect(lister.ListRailPoolConfigsForNode(ctx, node)).NotTo(ContainElement(ctrl.Request{NamespacedName: key}))
		Expect(lister.ListRailPoolConfigsForNode(ctx, nil)).To(ContainElement(ctrl.Request{NamespacedName: key}))
		Expect(os.WriteFile(socket, nil, 0o600)).To(Succeed())
		cleanup.EXPECT().Execute(query).Return("", nil)
		Expect(reconcile()).To(BeZero())
		node.Labels = nodes[0].Labels
		Expect(k8sClient.Update(ctx, node)).To(Succeed())

		By("restoring XPlane when trusted mode is re-enabled")
		r.exec = ovs
		Expect(k8sClient.Get(ctx, key, pool)).To(Succeed())
		pool.Spec.UntrustedHost = false
		Expect(k8sClient.Update(ctx, pool)).To(Succeed())
		if !planned {
			Expect(reconcile()).To(BeZero())
			Expect(pool.Status.NodeStates).To(ConsistOf(HaveField("State", v1alpha2.SyncStatusInProgress)))
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(ds), &appsv1.DaemonSet{}))).To(BeTrue())
		}
		for i := range state.Status.Interfaces {
			state.Status.Interfaces[i].EswitchMode = sriovv1.ESwithModeSwitchDev
		}
		Expect(k8sClient.Status().Update(ctx, state)).To(Succeed())
		Expect(reconcile()).To(BeZero())
		Expect(fetch().UID).NotTo(Equal(ds.UID))
		Expect(k8sClient.Get(ctx, rail, &sriovv1.OVSNetwork{})).To(Succeed())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, rail, &sriovv1.SriovNetwork{}))).To(BeTrue())

		Expect(k8sClient.Get(ctx, key, pool)).To(Succeed())
		pool.Finalizers = nil
		Expect(k8sClient.Update(ctx, pool)).To(Succeed())
	},
		Entry("with a DMS plan", true),
		Entry("without a DMS plan", false),
	)

	It("updates the OVSNetwork traffic class from the plan or the standalone pool setting", func() {
		ensureExtraSRIOVCRDsInstalled()
		rt := pool.Spec.RailTopology[0]
		rt.NicSelector.PfNames = []string{"eth0"}
		check := func(host *hostPlan, expected string) {
			Expect(r.reconcileRailTopology(ctx, pool, rt, host)).To(Succeed())
			network := &sriovv1.OVSNetwork{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: rt.Name, Namespace: ns.Name}, network)).To(Succeed())
			Expect(network.Spec.MetaPluginsConfig).To(MatchJSON(`{"type":"rdma","rdmaQoS":` + expected + `,"args":{"cni":{"rdmaDeviceName":"rdma_rail0"}}}`))
		}
		const withTC = `{"tos":96,"tc":96}`
		const withoutTC = `{"tos":96}`

		By("using the blueprint's true default even when the pool flag is false")
		host, err := r.poolHostPlan(ctx, pool)
		Expect(err).NotTo(HaveOccurred())
		check(host, withoutTC)

		By("leaving the network unchanged when no worker can compile the plan")
		check(nil, withoutTC)

		By("honoring the plan's explicit false even when the pool flag is true")
		pool.Spec.XGS = true
		Expect(k8sClient.Update(ctx, pool)).To(Succeed())
		params.Spec.Parameters = map[string]string{"SP_XGS": "false"}
		Expect(k8sClient.Update(ctx, params)).To(Succeed())
		host, err = r.poolHostPlan(ctx, pool)
		Expect(err).NotTo(HaveOccurred())
		check(host, withTC)

		By("using the pool flag once the reference is removed")
		pool.Spec.DMSPlanParamsRef = ""
		check(nil, withoutTC)
		pool.Spec.XGS = false
		check(nil, withTC)
	})

	It("updates OVSNetwork tos and tc from blueprint knobs and omits fields set to -1", func() {
		ensureExtraSRIOVCRDsInstalled()
		updateBlueprint := func(extraSteps []map[string]any) {
			var doc map[string]any
			Expect(yaml.Unmarshal([]byte(blueprint.Data[blueprintDataKey]), &doc)).To(Succeed())
			family := doc["features"].(map[string]any)["family"].(map[string]any)
			for _, name := range []string{"prepare.yaml", "runtime.yaml"} {
				reqParams := family[name].(map[string]any)["required_params"].(map[string]any)
				reqParams["roce_tos"] = map[string]any{"type": "int", "default": 48}
				reqParams["roce_tc"] = map[string]any{"type": "int", "default": 32}
			}
			feature := family["runtime.yaml"].(map[string]any)
			baseStep := map[string]any{"type": "knob", "path": "/nvidia/cc/slot/[0]", "values": map[string]any{"enabled": true}}
			steps := append([]any{baseStep}, func() []any {
				out := make([]any, len(extraSteps))
				for i, s := range extraSteps {
					out[i] = s
				}
				return out
			}()...)
			feature["steps"] = steps
			data, err := yaml.Marshal(doc)
			Expect(err).NotTo(HaveOccurred())
			blueprint.Data[blueprintDataKey] = string(data)
			Expect(k8sClient.Update(ctx, blueprint)).To(Succeed())
		}

		updateBlueprint([]map[string]any{{
			"type":         "knob",
			"path":         "/nvidia/roce/tos",
			"target_class": "pf_rdma_scope",
			"values": map[string]any{
				"value":         "@params.roce_tos",
				"traffic-class": "@params.roce_tc",
			},
		}})

		rt := pool.Spec.RailTopology[0]
		rt.NicSelector.PfNames = []string{"eth0"}
		check := func(planParams map[string]string, expected string) {
			params.Spec.Parameters = planParams
			Expect(k8sClient.Update(ctx, params)).To(Succeed())
			host, err := r.poolHostPlan(ctx, pool)
			Expect(err).NotTo(HaveOccurred())
			Expect(r.reconcileRailTopology(ctx, pool, rt, host)).To(Succeed())
			network := &sriovv1.OVSNetwork{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: rt.Name, Namespace: ns.Name}, network)).To(Succeed())
			Expect(network.Spec.MetaPluginsConfig).To(MatchJSON(`{"type":"rdma","rdmaQoS":` + expected + `,"args":{"cni":{"rdmaDeviceName":"rdma_rail0"}}}`))
		}

		By("using blueprint defaults via @params references")
		check(nil, `{"tos":48,"tc":32}`)

		By("using explicit plan values for @params references")
		check(map[string]string{"roce_tos": "106", "roce_tc": "12"}, `{"tos":106,"tc":12}`)

		By("omitting tc when set to -1")
		check(map[string]string{"roce_tos": "106", "roce_tc": "-1"}, `{"tos":106}`)

		By("omitting tos when set to -1")
		check(map[string]string{"roce_tos": "-1", "roce_tc": "12"}, `{"tc":12}`)

		By("omitting both tos and tc when both are set to -1")
		check(map[string]string{"roce_tos": "-1", "roce_tc": "-1"}, `{}`)

		By("supporting explicit /nvidia/qos/ets/tc-mapping/[N] and literal knob values")
		updateBlueprint([]map[string]any{
			{
				"type":         "knob",
				"path":         "/nvidia/roce/tos",
				"target_class": "pf_rdma_scope",
				"values":       map[string]any{"value": 64},
			},
			{
				"type":         "knob",
				"path":         "/nvidia/qos/ets/tc-mapping/[1]",
				"target_class": "pf_rdma_scope",
				"values":       map[string]any{"traffic-class": 96},
			},
		})
		check(nil, `{"tos":64,"tc":96}`)

		By("keeping SriovNetwork defaults unchanged for untrusted hosts")
		host, err := r.poolHostPlan(ctx, pool)
		Expect(err).NotTo(HaveOccurred())
		untrustedSpec := pool.Spec
		untrustedSpec.UntrustedHost = true
		Expect(railMetaPlugins(&rt, false, &untrustedSpec, host)).To(MatchJSON(`{"type":"rdma","rdmaQoS":{"tos":96,"tc":96},"args":{"cni":{"rdmaDeviceName":"rdma_rail0"}}}`))
	})

	It("ignores inactive conditional QoS features when extracting tos and tc", func() {
		ensureExtraSRIOVCRDsInstalled()
		var doc map[string]any
		Expect(yaml.Unmarshal([]byte(blueprint.Data[blueprintDataKey]), &doc)).To(Succeed())
		profile := doc["profiles"].(map[string]any)["sample.yaml"].(map[string]any)
		profile["stages"].(map[string]any)["configure"] = []any{"runtime", "qos-xgs", "qos-non-xgs"}
		family := doc["features"].(map[string]any)["family"].(map[string]any)
		family["qos-xgs.yaml"] = map[string]any{
			"name": "qos-xgs", "stage": "configure", "phase": "boot",
			"execution_group": "link-runtime", "per_nic": true,
			"condition": "@params.SP_XGS == true",
			"steps": []any{map[string]any{
				"type": "knob", "path": "/nvidia/roce/tos",
				"values": map[string]any{"value": 106, "traffic-class": -1},
			}},
		}
		family["qos-non-xgs.yaml"] = map[string]any{
			"name": "qos-non-xgs", "stage": "configure", "phase": "boot",
			"execution_group": "link-runtime", "per_nic": true,
			"condition": "@params.SP_XGS == false",
			"steps": []any{map[string]any{
				"type": "knob", "path": "/nvidia/roce/tos",
				"values": map[string]any{"value": 48, "traffic-class": 32},
			}},
		}
		data, err := yaml.Marshal(doc)
		Expect(err).NotTo(HaveOccurred())
		blueprint.Data[blueprintDataKey] = string(data)
		Expect(k8sClient.Update(ctx, blueprint)).To(Succeed())

		rt := pool.Spec.RailTopology[0]
		rt.NicSelector.PfNames = []string{"eth0"}
		check := func(spxgs, expected string) {
			params.Spec.Parameters = map[string]string{"SP_XGS": spxgs}
			Expect(k8sClient.Update(ctx, params)).To(Succeed())
			host, err := r.poolHostPlan(ctx, pool)
			Expect(err).NotTo(HaveOccurred())
			Expect(r.reconcileRailTopology(ctx, pool, rt, host)).To(Succeed())
			network := &sriovv1.OVSNetwork{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: rt.Name, Namespace: ns.Name}, network)).To(Succeed())
			Expect(network.Spec.MetaPluginsConfig).To(MatchJSON(`{"type":"rdma","rdmaQoS":` + expected + `,"args":{"cni":{"rdmaDeviceName":"rdma_rail0"}}}`))
		}

		By("applying qos-xgs and ignoring inactive qos-non-xgs when SP_XGS is true")
		check("true", `{"tos":106}`)

		By("applying qos-non-xgs and ignoring inactive qos-xgs when SP_XGS is false")
		check("false", `{"tos":48,"tc":32}`)

		By("rejecting a parameter used only in a QoS condition when set in target map defaults")
		Expect(yaml.Unmarshal([]byte(blueprint.Data[blueprintDataKey]), &doc)).To(Succeed())
		family = doc["features"].(map[string]any)["family"].(map[string]any)
		qosXGS := family["qos-xgs.yaml"].(map[string]any)
		qosXGS["required_params"] = map[string]any{
			"enable_qos": map[string]any{"type": "enum", "allowed": []any{true, false}, "default": false},
		}
		qosXGS["condition"] = "@params.enable_qos == true"
		target := doc["targetMaps"].(map[string]any)["test.yaml"].(map[string]any)
		target["defaults"] = map[string]any{"enable_qos": true}
		data, err = yaml.Marshal(doc)
		Expect(err).NotTo(HaveOccurred())
		blueprint.Data[blueprintDataKey] = string(data)
		Expect(k8sClient.Update(ctx, blueprint)).To(Succeed())
		_, err = r.poolHostPlan(ctx, pool)
		Expect(err).To(MatchError(ContainSubstring("enable_qos is pool-wide")))
	})

	It("inherits parent profile QoS and applies child overrides including -1", func() {
		ensureExtraSRIOVCRDsInstalled()
		var doc map[string]any
		Expect(yaml.Unmarshal([]byte(blueprint.Data[blueprintDataKey]), &doc)).To(Succeed())
		profiles := doc["profiles"].(map[string]any)
		profiles["base.yaml"] = map[string]any{
			"name": "base", "family": "test", "deployable": false,
			"stages": map[string]any{
				"prepare":   []any{"prepare"},
				"configure": []any{"runtime", "qos-parent"},
			},
			"defaults": map[string]any{"planes": 1},
		}
		profiles["child-inherit.yaml"] = map[string]any{
			"name": "child-inherit", "extends": "base", "family": "test", "deployable": true,
		}
		profiles["child-override.yaml"] = map[string]any{
			"name": "child-override", "extends": "base", "family": "test", "deployable": true,
			"stages": map[string]any{
				"configure": []any{"qos-child"},
			},
		}
		family := doc["features"].(map[string]any)["family"].(map[string]any)
		family["qos-parent.yaml"] = map[string]any{
			"name": "qos-parent", "stage": "configure", "phase": "boot",
			"execution_group": "link-runtime", "per_nic": true,
			"steps": []any{map[string]any{
				"type": "knob", "path": "/nvidia/roce/tos",
				"values": map[string]any{"value": 48, "traffic-class": 32},
			}},
		}
		family["qos-child.yaml"] = map[string]any{
			"name": "qos-child", "stage": "configure", "phase": "boot",
			"execution_group": "link-runtime", "per_nic": true,
			"steps": []any{map[string]any{
				"type": "knob", "path": "/nvidia/roce/tos",
				"values": map[string]any{"value": 106, "traffic-class": -1},
			}},
		}
		data, err := yaml.Marshal(doc)
		Expect(err).NotTo(HaveOccurred())
		blueprint.Data[blueprintDataKey] = string(data)
		Expect(k8sClient.Update(ctx, blueprint)).To(Succeed())

		rt := pool.Spec.RailTopology[0]
		rt.NicSelector.PfNames = []string{"eth0"}
		check := func(profileName, expected string) {
			params.Spec.Profile = profileName
			Expect(k8sClient.Update(ctx, params)).To(Succeed())
			host, err := r.poolHostPlan(ctx, pool)
			Expect(err).NotTo(HaveOccurred())
			Expect(r.reconcileRailTopology(ctx, pool, rt, host)).To(Succeed())
			network := &sriovv1.OVSNetwork{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: rt.Name, Namespace: ns.Name}, network)).To(Succeed())
			Expect(network.Spec.MetaPluginsConfig).To(MatchJSON(`{"type":"rdma","rdmaQoS":` + expected + `,"args":{"cni":{"rdmaDeviceName":"rdma_rail0"}}}`))
		}

		By("inheriting tos and tc from the parent profile")
		check("child-inherit", `{"tos":48,"tc":32}`)

		By("applying child profile overrides including -1 to omit tc")
		check("child-override", `{"tos":106}`)
	})

	It("returns errors instead of falling back when RDMA QoS extraction fails", func() {
		_, err := extractPlanRDMAQoS([]byte("::: /nvidia/roce/tos\n\t["), plan.PlanInfo{Profile: "sample"})
		Expect(err).To(MatchError(ContainSubstring("parse blueprint for RDMA QoS")))

		badCondYAML := `
profiles:
  sample.yaml:
    name: sample
    stages: {configure: [qos]}
features:
  family:
    qos.yaml:
      name: qos
      stage: configure
      condition: "not_a_bool"
      steps:
      - type: knob
        path: /nvidia/roce/tos
        values: {value: 48}
`
		_, err = extractPlanRDMAQoS([]byte(badCondYAML), plan.PlanInfo{Profile: "sample"})
		Expect(err).To(MatchError(ContainSubstring(`feature "qos" condition`)))

		badParamYAML := `
profiles:
  sample.yaml:
    name: sample
    stages: {configure: [qos]}
features:
  family:
    qos.yaml:
      name: qos
      stage: configure
      steps:
      - type: knob
        path: /nvidia/roce/tos
        values: {value: "@params.roce_tos"}
`
		_, err = extractPlanRDMAQoS([]byte(badParamYAML), plan.PlanInfo{
			Profile:    "sample",
			Parameters: map[string]any{"roce_tos": "not-an-int"},
		})
		Expect(err).To(MatchError(ContainSubstring(`non-integer value`)))
	})

	It("evaluates negated comparisons with comparison before not", func() {
		negCondYAML := `
profiles:
  sample.yaml:
    name: sample
    stages: {configure: [qos]}
features:
  family:
    qos.yaml:
      name: qos
      stage: configure
      steps:
      - type: knob
        path: /nvidia/roce/tos
        condition: "not @params.roce_tc == -1"
        values: {value: 48, traffic-class: "@params.roce_tc"}
`
		got, err := extractPlanRDMAQoS([]byte(negCondYAML), plan.PlanInfo{
			Profile:    "sample",
			Parameters: map[string]any{"roce_tc": -1},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(got.tos).To(BeNil())
		Expect(got.tc).To(BeNil())

		got, err = extractPlanRDMAQoS([]byte(negCondYAML), plan.PlanInfo{
			Profile:    "sample",
			Parameters: map[string]any{"roce_tc": 3},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(got.tos).To(Equal(ptr.To(48)))
		Expect(got.tc).To(Equal(ptr.To(3)))
	})

	It("preserves operator keywords inside quoted strings in conditions", func() {
		quotedCondYAML := `
profiles:
  sample.yaml:
    name: sample
    stages: {configure: [qos]}
features:
  family:
    qos.yaml:
      name: qos
      stage: configure
      condition: "@params.text == 'not' and @params.mode == \"True or False\""
      steps:
      - type: knob
        path: /nvidia/roce/tos
        values: {value: 48}
`
		got, err := extractPlanRDMAQoS([]byte(quotedCondYAML), plan.PlanInfo{
			Profile:    "sample",
			Parameters: map[string]any{"text": "not", "mode": "True or False"},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(got.tos).To(Equal(ptr.To(48)))
	})

	It("suspends XPlane after the last multiplane rail is removed and restores it when the rail returns", func() {
		ensureExtraSRIOVCRDsInstalled()
		Expect(stage(0)).To(Succeed())
		host, err := r.poolHostPlan(ctx, pool)
		Expect(err).NotTo(HaveOccurred())
		single := pool.DeepCopy()
		single.Spec.RailTopology[0].NicSelector.PfNames = []string{"eth0"}
		ovs := exec.NewMockAPI(gomock.NewController(GinkgoT()))
		r.exec = ovs
		ovs.EXPECT().Execute("ovs-vsctl --bare --columns=name find Bridge external_ids:spectrum-x-pool="+string(pool.UID)).Return("", nil)
		Expect(r.reconcileRailTopologies(ctx, single, host)).To(Succeed())
		suspended := fetch()
		Expect(suspended.Spec.Template.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms).To(Equal([]corev1.NodeSelectorTerm{{}}))
		Expect(r.suspendXPlane(ctx, single)).To(Succeed())
		Expect(fetch().ResourceVersion).To(Equal(suspended.ResourceVersion))
		Expect(stage(0)).To(Succeed())
		Expect(fetch().Spec.Template.Spec.Affinity).To(BeNil())
	})

	It("writes a changed artifact for a new pod mount without changing the workload", func() {
		Expect(stage(0)).To(Succeed())
		before := fetch()
		blueprint.Data[blueprintDataKey] = strings.ReplaceAll(blueprint.Data[blueprintDataKey], "mtu = 9216", "mtu = 9000")
		Expect(k8sClient.Update(ctx, blueprint)).To(Succeed())
		Expect(stage(0)).To(Succeed())
		Expect(fetch().ResourceVersion).To(Equal(before.ResourceVersion))
		data, err := os.ReadFile(filepath.Join(roots[0], configPath(before)))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(data)).To(Equal(strings.ReplaceAll(content, "9216", "9000")))
	})
	It("passes an authored OVSDB topology configuration through unchanged", func() {
		var doc map[string]any
		Expect(yaml.Unmarshal([]byte(blueprint.Data[blueprintDataKey]), &doc)).To(Succeed())
		ovsContent := "operational_mode = \"spx-ra\"\n"
		doc["templates"] = map[string]any{"spcx/ra24/xplane/xplane.toml.j2": ovsContent}
		data, err := yaml.Marshal(doc)
		Expect(err).NotTo(HaveOccurred())
		blueprint.Data[blueprintDataKey] = string(data)
		Expect(k8sClient.Update(ctx, blueprint)).To(Succeed())
		Expect(stage(0)).To(Succeed())
		written, err := os.ReadFile(filepath.Join(roots[0], configPath(fetch())))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(written)).To(Equal(ovsContent))
	})
	DescribeTable("rejects per-host defaults for shared settings", func(key string, value any) {
		var doc map[string]any
		Expect(yaml.Unmarshal([]byte(blueprint.Data[blueprintDataKey]), &doc)).To(Succeed())
		target := doc["targetMaps"].(map[string]any)["test.yaml"].(map[string]any)
		target["defaults"] = map[string]any{key: value}
		feature := doc["features"].(map[string]any)["family"].(map[string]any)["runtime.yaml"].(map[string]any)
		feature["required_params"].(map[string]any)["ovs_other_config"] = map[string]any{
			"type": "map", "required": false, "default": map[string]any{"max-idle": "300000"},
		}
		data, err := yaml.Marshal(doc)
		Expect(err).NotTo(HaveOccurred())
		blueprint.Data[blueprintDataKey] = string(data)
		Expect(k8sClient.Update(ctx, blueprint)).To(Succeed())
		Expect(stage(0)).To(MatchError(ContainSubstring(key + " is pool-wide")))
	},
		Entry("OVS config", "ovs_other_config", map[string]any{"max-idle": "100"}),
		Entry("XGS", "SP_XGS", false),
	)

	DescribeTable("discards changes during discovery", func(input string) {
		r.discover = func(ctx context.Context) (device.Inventory, error) {
			switch input {
			case "rail pool":
				updated := pool.DeepCopy()
				updated.Spec.NumVfs++
				Expect(k8sClient.Update(ctx, updated)).To(Succeed())
			case "plan":
				params.Spec.Parameters = map[string]string{"planes": "2"}
				Expect(k8sClient.Update(ctx, params)).To(Succeed())
			case "blueprint":
				blueprint.Data[blueprintDataKey] += "\n# new revision"
				Expect(k8sClient.Update(ctx, blueprint)).To(Succeed())
			}
			return planTestInventory(), nil
		}
		Expect(stage(0)).To(MatchError(ContainSubstring(input + " changed during discovery")))
	},
		Entry("when the pool changes", "rail pool"),
		Entry("when the plan changes", "plan"),
		Entry("when the blueprint changes", "blueprint"),
	)

	It("requires exactly the verified patch pairs in the rendered groups", func() {
		const group = "[interfaces.groups.rail0]\npfs_plane_map = {eth0 = 0, eth1 = 1}\n"
		const ports = `patch_port = {name = "patch-xplane-to-br-rail-rail0", peer = "patch-br-rail-rail0-to-xplane"}`
		check := func(toml string) error { return checkXplaneTopology([]byte(toml), pool.Spec.RailTopology) }
		Expect(check(group + ports)).To(Succeed())
		Expect(check(group)).To(MatchError(ContainSubstring("verified patch ports")))
		Expect(check(group + strings.Replace(ports, "rail0-to-xplane", "rail1-to-xplane", 1))).To(MatchError(ContainSubstring("verified patch ports")))
		Expect(check(group + ports + "\n[interfaces.groups.other]")).To(MatchError(ContainSubstring("unexpected XPlane interface groups")))
	})

	It("accepts quoted OVS atoms but requires literal bridge names and exact peer values", func() {
		rail := pool.Spec.RailTopology[0]
		rail.Name = "1rail"
		rails := []v1alpha2.RailTopology{rail}
		ovs := exec.NewMockAPI(gomock.NewController(GinkgoT()))
		r.exec = ovs
		const output = "br-xplane\npatch\npatch-br-rail-1rail-to-xplane\n\"1rail\"\nbr-rail-1rail\npatch\npatch-xplane-to-br-rail-1rail"
		ovs.EXPECT().Execute(gomock.Any()).Return(output, nil)
		ports, err := r.xplanePatchPorts(rails)
		Expect(err).NotTo(HaveOccurred())
		Expect(ports).To(HaveKeyWithValue("1rail", map[string]string{
			"name": "patch-xplane-to-br-rail-1rail", "peer": "patch-br-rail-1rail-to-xplane",
		}))
		for _, invalid := range []string{
			strings.Replace(output, "br-xplane", `"br-xplane"`, 1),
			strings.Replace(output, `"1rail"`, `"1rail`, 1),
			strings.Replace(output, "patch-br-rail-1rail-to-xplane", `"wrong-peer"`, 1),
			output + "\nextra",
		} {
			ovs.EXPECT().Execute(gomock.Any()).Return(invalid, nil)
			_, err := r.xplanePatchPorts(rails)
			Expect(err).To(HaveOccurred())
		}
	})

	It("binds local patch ports only after checking OVS and keeps the plan unchanged", func() {
		var doc map[string]any
		Expect(yaml.Unmarshal([]byte(blueprint.Data[blueprintDataKey]), &doc)).To(Succeed())
		profile := doc["profiles"].(map[string]any)["sample.yaml"].(map[string]any)
		profile["params_override"] = map[string]any{patchPortsParam: map[string]any{"required": false}}
		profile["defaults"].(map[string]any)[patchPortsParam] = map[string]any{}
		feature := doc["features"].(map[string]any)["family"].(map[string]any)["runtime.yaml"].(map[string]any)
		feature["required_params"].(map[string]any)[patchPortsParam] = map[string]any{"type": "map", "required": false}
		steps := feature["steps"].([]any)
		feature["steps"] = steps[:len(steps)-1]
		doc["features"].(map[string]any)["family"].(map[string]any)["xplane.yaml"] = map[string]any{
			"name": "xplane", "phase": "boot", "execution_group": "link-runtime", "per_nic": false,
			"condition": "@params.xplane_patch_ports != @defaults.xplane_patch_ports", "steps": steps[len(steps)-1:],
		}
		profile["stages"].(map[string]any)["configure"] = []any{"runtime", "xplane"}
		doc["templates"] = map[string]any{"spcx/ra24/xplane/xplane.toml.j2": `[interfaces.groups.rail0]
pfs_plane_map = {eth0 = 0, eth1 = 1}
patch_port = {name = "{{ params.xplane_patch_ports.rail0.name }}", peer = "{{ params.xplane_patch_ports.rail0.peer }}"}
`}
		data, err := yaml.Marshal(doc)
		Expect(err).NotTo(HaveOccurred())
		blueprint.Data[blueprintDataKey] = string(data)
		Expect(k8sClient.Update(ctx, blueprint)).To(Succeed())

		ovs := exec.NewMockAPI(gomock.NewController(GinkgoT()))
		r.exec = ovs
		const state = "br-xplane\npatch\npatch-br-rail-rail0-to-xplane\nrail0\nbr-rail-rail0\npatch\npatch-xplane-to-br-rail-rail0"
		ovs.EXPECT().Execute(gomock.Any()).Return(state, nil)
		Expect(stage(0)).To(Succeed())
		path := filepath.Join(roots[0], configPath(fetch()))
		written, err := os.ReadFile(path)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(written)).To(ContainSubstring(`patch_port = {name = "patch-xplane-to-br-rail-rail0", peer = "patch-br-rail-rail0-to-xplane"}`))
		Expect(params.Spec.Parameters).NotTo(HaveKey(patchPortsParam))
		Expect(configPath(fetch())).To(Equal(filepath.Join("/var/run/openvswitch/spectrum-x/plans", string(pool.UID), "xplane.toml")))
		// Reboot clears /run. The required File mount waits for fresh OVS bindings.
		Expect(os.Remove(path)).To(Succeed())
		ovs.EXPECT().Execute(gomock.Any()).Return("", os.ErrNotExist)
		Expect(stage(0)).To(MatchError(ContainSubstring("read XPlane patch ports")))
		_, err = os.Stat(path)
		Expect(os.IsNotExist(err)).To(BeTrue())
		ovs.EXPECT().Execute(gomock.Any()).Return(state, nil)
		Expect(stage(0)).To(Succeed())

		ovs.EXPECT().Execute(gomock.Any()).Return(strings.Replace(state, "br-xplane", "br-other", 1), nil)
		Expect(stage(0)).To(MatchError(ContainSubstring("rail bridges or peers")))
		ovs.EXPECT().Execute(gomock.Any()).Return(state, nil)
		pool.Spec.RailTopology[0].SwPlane = 1
		Expect(stage(0)).To(MatchError(ContainSubstring("inconsistent plane")))
		unchanged, err := os.ReadFile(path)
		Expect(err).NotTo(HaveOccurred())
		Expect(unchanged).To(Equal(written))
	})

	It("publishes and renders PCI-ordered rails when no blueprint map matches", func() {
		// Neither NIC matches the authored 0000:03:00.0. Discovery returns rail 1 first.
		r.discover = func(context.Context) (device.Inventory, error) {
			inventory := planTestInventory()
			first := &inventory.Devices[0]
			first.ID, first.Ports[0].PCI = "nic-a", "0001:02:00.0"
			second := planTestInventory().Devices[0]
			second.ID, second.Ports[0].PCI = "nic-b", "0000:04:00.0"
			second.Ports[0].Netdev, second.Ports[0].RDMA = "eth1", "mlx5_1"
			inventory.Devices = append(inventory.Devices, second)
			return inventory, nil
		}
		var doc map[string]any
		Expect(yaml.Unmarshal([]byte(blueprint.Data[blueprintDataKey]), &doc)).To(Succeed())
		doc["templates"] = map[string]any{"spcx/ra24/xplane/xplane.toml.j2": `operational_mode = "spx-ra"
{% for d in devices %}# rail {{ d.rail }} = {{ d.bdf }}
{% endfor %}`}
		data, err := yaml.Marshal(doc)
		Expect(err).NotTo(HaveOccurred())
		blueprint.Data[blueprintDataKey] = string(data)
		Expect(k8sClient.Update(ctx, blueprint)).To(Succeed())

		publisher := NewDMSPlanParamsReconciler(k8sClient, k8sClient, r.nodeName)
		publisher.discover = r.discover
		_, err = publisher.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(params)})
		Expect(err).NotTo(HaveOccurred())
		stored := &dmsv1.DMSPlanParams{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(params), stored)).To(Succeed())
		Expect(stored.Spec.TargetMap).To(BeNil())
		entry := stored.Status.TargetMapByHost[r.nodeName]
		Expect(meta.IsStatusConditionTrue(entry.Conditions, planResolved)).To(BeTrue(), "%v", entry.Conditions)
		Expect(entry.PreBreakout).NotTo(BeNil())
		Expect(entry.PreBreakout.Targets).To(HaveLen(2))

		Expect(stage(0)).To(Succeed())
		written, err := os.ReadFile(filepath.Join(roots[0], configPath(fetch())))
		Expect(err).NotTo(HaveOccurred())
		for rail, bdf := range []string{"0000:04:00.0", "0001:02:00.0"} {
			target := entry.PreBreakout.Targets[rail]
			Expect(target.Role).To(Equal("ew"))
			Expect(target.Rail).To(Equal(ptr.To(int32(rail))))
			Expect(target.BDF).To(Equal(bdf))
			Expect(string(written)).To(ContainSubstring("# rail %d = %s", rail, bdf))
		}
	})
	It("renders projected xplane TOML using the explicit target map and declared string parameters", func() {
		var doc map[string]any
		Expect(yaml.Unmarshal([]byte(blueprint.Data[blueprintDataKey]), &doc)).To(Succeed())
		doc["templates"] = map[string]any{"spcx/ra24/xplane/xplane.toml.j2": `operational_mode = "spx-ra"
# rail={{ devices[0].rail }} planes={{ params.planes }} overlay={% if params.overlay %}on{% else %}off{% endif %} spxgs={% if params.SP_XGS %}on{% else %}off{% endif %}
`}
		data, err := yaml.Marshal(doc)
		Expect(err).NotTo(HaveOccurred())
		blueprint.Data[blueprintDataKey] = string(data)
		Expect(k8sClient.Update(ctx, blueprint)).To(Succeed())
		params.Spec.TargetMap = explicitPlanTestTargetMap()
		params.Spec.Parameters = map[string]string{"planes": "1", "overlay": "false", "SP_XGS": "false"}
		Expect(k8sClient.Update(ctx, params)).To(Succeed())
		Expect(stage(0)).To(Succeed())
		written, err := os.ReadFile(filepath.Join(roots[0], configPath(fetch())))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(written)).To(ContainSubstring("# rail=2 planes=1 overlay=off spxgs=off"))
	})
	It("rejects invalid service input without changing the existing file or workload", func() {
		Expect(stage(0)).To(Succeed())
		before := fetch()
		blueprint.Data[blueprintDataKey] = strings.ReplaceAll(blueprint.Data[blueprintDataKey], "spcx-doca-xplane-boot", "another-service")
		Expect(k8sClient.Update(ctx, blueprint)).To(Succeed())
		Expect(stage(0)).To(MatchError(ContainSubstring("service not selected by plan")))
		Expect(fetch().ResourceVersion).To(Equal(before.ResourceVersion))
		data, err := os.ReadFile(filepath.Join(roots[0], configPath(before)))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(data)).To(Equal(content))
	})
	It("rejects selector mismatch before changing the existing file", func() {
		Expect(stage(0)).To(Succeed())
		before := fetch()
		params.Spec.NodeSelector = map[string]string{"other": "pool"}
		Expect(k8sClient.Update(ctx, params)).To(Succeed())
		Expect(stage(0)).To(MatchError(ContainSubstring("does not select pool node")))
		Expect(fetch().ResourceVersion).To(Equal(before.ResourceVersion))
	})
	It("fails closed on local write failure and maps referenced input events", func() {
		Expect(r.xplanePlanInputToPools(ctx, params)).To(HaveLen(1))
		Expect(r.xplanePlanInputToPools(ctx, blueprint)).To(HaveLen(1))
		Expect(r.xplanePlanInputToPools(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: ns.Name}})).To(BeEmpty())
		r.hostRoot = filepath.Join(GinkgoT().TempDir(), "not-a-directory")
		Expect(os.WriteFile(r.hostRoot, []byte("file"), 0o600)).To(Succeed())
		host, err := r.poolHostPlan(ctx, pool)
		Expect(err).NotTo(HaveOccurred())
		Expect(r.deployXplane(ctx, pool, host, operatorConfig)).To(MatchError(ContainSubstring("write xplane configuration")))
		ds := &appsv1.DaemonSet{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "xplane-ds", Namespace: ns.Name}, ds)).NotTo(Succeed())
	})
})
