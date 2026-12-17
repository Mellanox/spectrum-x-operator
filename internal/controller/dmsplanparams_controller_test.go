// Copyright 2026 NVIDIA CORPORATION & AFFILIATES
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"time"

	dmsv1 "github.com/Mellanox/dms-lib/api/v1alpha1"
	"github.com/Mellanox/dms-lib/pkg/device"
	"github.com/Mellanox/dms-lib/pkg/plan"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

func planTestHost(ctx context.Context) *hostPlan {
	GinkgoHelper()
	GinkgoT().Setenv("DMS_SCHEMA_PATH", "testdata/dms/yang")
	data, err := os.ReadFile("testdata/dms/blueprint.yaml")
	Expect(err).NotTo(HaveOccurred())
	host, err := buildHostPlan(ctx, dmsv1.DMSPlanSpec{}, data, func(context.Context) (device.Inventory, error) {
		return planTestInventory(), nil
	})
	Expect(err).NotTo(HaveOccurred())
	return host
}

func planTestInventory() device.Inventory {
	return device.Inventory{Complete: true, Issues: []device.DiscoveryIssue{}, Devices: []device.Device{{
		ID: "0000:03:00", Type: "1023", SerialNumber: "shared", PartNumber: "", PSID: "", FirmwareVersion: "",
		ModelName: "ConnectX-8", DPU: false, SuperNIC: true, NetworkBay: nil,
		Ports: []device.Port{{
			PCI: "0000:03:00.0", Netdev: "eth0", RDMA: "mlx5_0", Fwctl: "",
			PhysicalPortIndex: ptr.To(0), PFIndex: ptr.To(0), UplinkRepresentor: "", VFs: []device.VirtualFunction{},
		}},
	}}}
}

func explicitPlanTestTargetMap() *dmsv1.TargetMap {
	target := dmsv1.TargetEntry{ID: "rail2", BDF: "0000:03:00.0", DeviceID: "0x1023", Role: "ew", Rail: ptr.To(int32(2))}
	post := target
	post.Plane = ptr.To(int32(0))
	return &dmsv1.TargetMap{
		SchemaVersion: 1, PlatformType: "test",
		PreBreakout:  &dmsv1.TargetMapStage{Targets: []dmsv1.TargetEntry{target}},
		PostBreakout: &dmsv1.TargetMapStage{Targets: []dmsv1.TargetEntry{post}},
	}
}

var _ = Describe("DMSPlanParams host resolution", func() {
	var (
		ns        *corev1.Namespace
		nodes     []corev1.Node
		params    *dmsv1.DMSPlanParams
		cm        *corev1.ConfigMap
		r         *DMSPlanParamsReconciler
		blueprint []byte
	)
	BeforeEach(func() {
		GinkgoT().Setenv("DMS_SCHEMA_PATH", "testdata/dms/yang")
		var err error
		blueprint, err = os.ReadFile("testdata/dms/blueprint.yaml")
		Expect(err).NotTo(HaveOccurred())
		ns = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "dms-plan-"}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		nodes = []corev1.Node{
			{ObjectMeta: metav1.ObjectMeta{Name: ns.Name + "-one", Labels: map[string]string{"dms-test": ns.Name, "enabled": "true"}}},
			{ObjectMeta: metav1.ObjectMeta{Name: ns.Name + "-two", Labels: map[string]string{"dms-test": ns.Name, "enabled": "true"}}},
		}
		for index := range nodes {
			Expect(k8sClient.Create(ctx, &nodes[index])).To(Succeed())
		}
		cm = &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "blueprint", Namespace: ns.Name}, Data: map[string]string{blueprintDataKey: string(blueprint)}}
		Expect(k8sClient.Create(ctx, cm)).To(Succeed())
		params = &dmsv1.DMSPlanParams{ObjectMeta: metav1.ObjectMeta{Name: "plan", Namespace: ns.Name}, Spec: dmsv1.DMSPlanSpec{
			NodeSelector: map[string]string{"dms-test": ns.Name, "enabled": "true"}, BlueprintRef: cm.Name,
			Profile: "sample", PlatformType: "test", TargetMap: nil, Parameters: map[string]string{},
		}}
		Expect(k8sClient.Create(ctx, params)).To(Succeed())
		r = NewDMSPlanParamsReconciler(k8sClient, k8sClient, nodes[0].Name)
		r.discover = func(context.Context) (device.Inventory, error) { return planTestInventory(), nil }
	})
	AfterEach(func() {
		for index := range nodes {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &nodes[index]))).To(Succeed())
		}
		Expect(k8sClient.Delete(ctx, ns)).To(Succeed())
	})
	fetch := func() *dmsv1.DMSPlanParams {
		latest := &dmsv1.DMSPlanParams{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(params), latest)).To(Succeed())
		return latest
	}
	resolved := func(index int) *hostResolution {
		return &hostResolution{nodeUID: nodes[index].UID, digest: blueprintDigest(blueprint), targetMap: &dmsv1.TargetMap{
			SchemaVersion: 1, PlatformType: "test", InventoryStage: "pre_breakout",
			PreBreakout: &dmsv1.TargetMapStage{Targets: []dmsv1.TargetEntry{{ID: "rail0", BDF: "0000:03:00.0", DeviceID: "0x1023", Rail: ptr.To(int32(0))}}},
		}}
	}
	It("watches blueprint and node changes through the registered controller", func() {
		manager, err := ctrl.NewManager(cfg, ctrl.Options{
			Scheme: k8sClient.Scheme(), Metrics: server.Options{BindAddress: "0"}, HealthProbeBindAddress: "0",
		})
		Expect(err).NotTo(HaveOccurred())
		reconciler := NewDMSPlanParamsReconciler(manager.GetClient(), manager.GetAPIReader(), nodes[0].Name)
		reconciler.discover = func(context.Context) (device.Inventory, error) { return planTestInventory(), nil }
		Expect(reconciler.SetupWithManager(manager)).To(Succeed())
		managerContext, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- manager.Start(managerContext) }()
		DeferCleanup(func() {
			cancel()
			Eventually(done, 10*time.Second).Should(Receive(BeNil()))
		})
		Eventually(func() bool {
			return meta.IsStatusConditionTrue(fetch().Status.TargetMapByHost[nodes[0].Name].Conditions, planResolved)
		}, 10*time.Second).Should(BeTrue())
		cm.Data[blueprintDataKey] = "invalid: ["
		Expect(k8sClient.Update(ctx, cm)).To(Succeed())
		Eventually(func() bool {
			return meta.IsStatusConditionFalse(fetch().Status.TargetMapByHost[nodes[0].Name].Conditions, planResolved)
		}, 10*time.Second).Should(BeTrue())
		nodes[0].Labels["enabled"] = "false"
		Expect(k8sClient.Update(ctx, &nodes[0])).To(Succeed())
		Eventually(func() map[string]dmsv1.HostTargetMap {
			return fetch().Status.TargetMapByHost
		}, 10*time.Second).ShouldNot(HaveKey(nodes[0].Name))
	})
	It("filters node status updates while retaining membership events", func() {
		before, after := nodes[0].DeepCopy(), nodes[0].DeepCopy()
		filter := planNodePredicate()
		after.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
		Expect(filter.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: after})).To(BeFalse())
		after.Labels["enabled"] = "false"
		Expect(filter.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: after})).To(BeTrue())
		after = before.DeepCopy()
		after.UID = "replacement"
		Expect(filter.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: after})).To(BeTrue())
		after = before.DeepCopy()
		after.DeletionTimestamp = ptr.To(metav1.Now())
		Expect(filter.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: after})).To(BeTrue())
		Expect(filter.Create(event.CreateEvent{Object: before})).To(BeTrue())
		Expect(filter.Delete(event.DeleteEvent{Object: before})).To(BeTrue())
	})
	It("maps ConfigMap changes only to same-namespace references and Node changes to all plans", func() {
		other := params.DeepCopy()
		other.Name, other.ResourceVersion, other.UID = "other", "", ""
		other.Spec.BlueprintRef = "another-blueprint"
		Expect(k8sClient.Create(ctx, other)).To(Succeed())
		ownRequest := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(params)}
		otherRequest := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(other)}
		Expect(r.plansForInput(ctx, cm)).To(ConsistOf(ownRequest))
		wrongNamespace := cm.DeepCopy()
		wrongNamespace.Namespace = "different-namespace"
		Expect(r.plansForInput(ctx, wrongNamespace)).To(BeEmpty())
		Expect(r.plansForInput(ctx, &nodes[0])).To(ContainElements(ownRequest, otherRequest))
	})
	It("stores planner strings and leaves their validation to the compiler", func() {
		params.Spec.Parameters = map[string]string{"planes": "0", "overlay": "", "SP_XGS": "false"}
		Expect(k8sClient.Update(ctx, params)).To(Succeed())
		stored := fetch()
		Expect(stored.Spec.Parameters).To(Equal(params.Spec.Parameters))
		options, err := planBuildOptions(stored.Spec)
		Expect(err).NotTo(HaveOccurred())
		Expect(options.TargetMap).To(Equal(plan.TargetMap{}))
		_, err = r.resolve(ctx, stored.Spec, blueprint)
		Expect(err).To(MatchError(ContainSubstring("planes")))
	})
	It("publishes the matching explicit map and preserves it when a later explicit map mismatches", func() {
		params.Spec.TargetMap = explicitPlanTestTargetMap()
		Expect(k8sClient.Update(ctx, params)).To(Succeed())
		request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(params)}
		_, err := r.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		good := fetch().Status.TargetMapByHost[nodes[0].Name]
		Expect(meta.IsStatusConditionTrue(good.Conditions, planResolved)).To(BeTrue())
		Expect(good.NodeUID).To(Equal(nodes[0].UID))
		Expect(good.ObservedGeneration).To(Equal(params.Generation))
		Expect(good.BlueprintDigest).To(Equal(blueprintDigest(blueprint)))
		Expect(good.PostBreakout.Targets[0].Rail).To(Equal(ptr.To(int32(2))))

		params = fetch()
		params.Spec.TargetMap.PreBreakout.Targets[0].BDF = "0000:04:00.0"
		params.Spec.TargetMap.PostBreakout.Targets[0].BDF = "0000:04:00.0"
		Expect(k8sClient.Update(ctx, params)).To(Succeed())
		_, err = r.Reconcile(ctx, request)
		Expect(err).NotTo(HaveOccurred())
		failed := fetch().Status.TargetMapByHost[nodes[0].Name]
		condition := meta.FindStatusCondition(failed.Conditions, planResolved)
		Expect(condition).NotTo(BeNil())
		Expect(condition.Status).To(Equal(metav1.ConditionFalse))
		Expect(condition.Message).To(ContainSubstring("no complete observed stage matches"))
		Expect(condition.ObservedGeneration).To(Equal(params.Generation))
		Expect(failed.TargetMap).To(Equal(good.TargetMap))
		Expect(failed.ObservedGeneration).To(Equal(good.ObservedGeneration))
	})
	It("retains the previous map as unresolved when its ConfigMap becomes unreadable", func() {
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(params)})
		Expect(err).NotTo(HaveOccurred())
		prior := fetch().Status.TargetMapByHost[nodes[0].Name]
		Expect(k8sClient.Delete(ctx, cm)).To(Succeed())
		_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(params)})
		Expect(err).NotTo(HaveOccurred())
		failed := fetch().Status.TargetMapByHost[nodes[0].Name]
		Expect(failed.TargetMap).To(Equal(prior.TargetMap))
		Expect(failed.BlueprintDigest).To(Equal(prior.BlueprintDigest))
		Expect(meta.IsStatusConditionFalse(failed.Conditions, planResolved)).To(BeTrue())
		Expect(meta.IsStatusConditionFalse(fetch().Status.Conditions, planResolved)).To(BeTrue())
	})
	It("resolves and compiles the full inventory then retains a map on partial discovery", func() {
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(params)})
		Expect(err).NotTo(HaveOccurred())
		good := fetch().Status.TargetMapByHost[nodes[0].Name]
		Expect(good.NodeUID).To(Equal(nodes[0].UID))
		Expect(good.BlueprintDigest).To(Equal(blueprintDigest(blueprint)))
		Expect(meta.IsStatusConditionTrue(good.Conditions, planResolved)).To(BeTrue())
		r.discover = func(context.Context) (device.Inventory, error) {
			return device.Inventory{Complete: false, Devices: nil, Issues: []device.DiscoveryIssue{{DeviceID: "0000:03:00", PCI: "0000:03:00.0", Err: errors.New("read failed")}}}, nil
		}
		_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(params)})
		Expect(err).NotTo(HaveOccurred())
		failed := fetch().Status.TargetMapByHost[nodes[0].Name]
		Expect(failed.TargetMap).To(Equal(good.TargetMap))
		Expect(meta.IsStatusConditionFalse(failed.Conditions, planResolved)).To(BeTrue())
	})
	It("merges concurrent host publications without losing either map", func() {
		r2 := NewDMSPlanParamsReconciler(k8sClient, k8sClient, nodes[1].Name)
		errorsByHost := make([]error, 2)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); errorsByHost[0] = r.publish(ctx, params, resolved(0)) }()
		go func() { defer wg.Done(); errorsByHost[1] = r2.publish(ctx, params, resolved(1)) }()
		wg.Wait()
		Expect(errorsByHost).To(Equal([]error{nil, nil}))
		latest := fetch()
		Expect(latest.Status.TargetMapByHost).To(HaveLen(2))
		Expect(meta.IsStatusConditionTrue(latest.Status.Conditions, planResolved)).To(BeTrue())
	})
	It("preserves literal nulls when adding and replacing target-map renderer values", func() {
		result := resolved(0)
		result.targetMap.Defaults = map[string]apiextensionsv1.JSON{
			"nullable": {Raw: []byte("null")}, "zero": {Raw: []byte("0")}, "disabled": {Raw: []byte("false")},
		}
		result.targetMap.Runtime = map[string]apiextensionsv1.JSON{"old": {Raw: []byte(`"value"`)}}
		Expect(r.publish(ctx, params, result)).To(Succeed())
		first := fetch().Status.TargetMapByHost[nodes[0].Name]
		defaults, err := json.Marshal(first.Defaults)
		Expect(err).NotTo(HaveOccurred())
		Expect(defaults).To(MatchJSON(`{"nullable":null,"zero":0,"disabled":false}`))
		result.targetMap.Runtime = map[string]apiextensionsv1.JSON{"new": {Raw: []byte("null")}}
		Expect(r.publish(ctx, params, result)).To(Succeed())
		second := fetch().Status.TargetMapByHost[nodes[0].Name]
		values, err := json.Marshal(second.Runtime)
		Expect(err).NotTo(HaveOccurred())
		Expect(values).To(MatchJSON(`{"new":null}`))
		Expect(meta.IsStatusConditionTrue(second.Conditions, planResolved)).To(BeTrue())
	})
	It("allows a scoped issue outside the sole explicit target map", func() {
		r.discover = func(context.Context) (device.Inventory, error) {
			inventory := planTestInventory()
			inventory.Issues = []device.DiscoveryIssue{{DeviceID: "unreadable-bf3", PCI: "0000:05:00.0", Err: errors.New("metadata unavailable")}}
			return inventory, nil
		}
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(params)})
		Expect(err).NotTo(HaveOccurred())
		Expect(meta.IsStatusConditionTrue(fetch().Status.TargetMapByHost[nodes[0].Name].Conditions, planResolved)).To(BeTrue())
	})
	It("preserves a previous map for selected, omitted requested, and uncorrelatable discovery issues", func() {
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(params)})
		Expect(err).NotTo(HaveOccurred())
		prior := fetch().Status.TargetMapByHost[nodes[0].Name].TargetMap
		for _, kind := range []string{"selected", "omitted", "unknown"} {
			r.discover = func(context.Context) (device.Inventory, error) {
				inventory := planTestInventory()
				issue := device.DiscoveryIssue{DeviceID: "0000:03:00", PCI: "0000:03:00.0", Err: errors.New("read failed")}
				if kind == "omitted" {
					inventory.Devices = nil
				}
				if kind == "unknown" {
					issue.DeviceID, issue.PCI = "", ""
				}
				inventory.Issues = []device.DiscoveryIssue{issue}
				return inventory, nil
			}
			_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(params)})
			Expect(err).NotTo(HaveOccurred())
			entry := fetch().Status.TargetMapByHost[nodes[0].Name]
			Expect(entry.TargetMap).To(Equal(prior))
			Expect(meta.IsStatusConditionFalse(entry.Conditions, planResolved)).To(BeTrue(), kind)
		}
	})
	It("does not infer the pre-breakout stage from a failed post-breakout ASIC", func() {
		cm.Data[blueprintDataKey] = strings.Replace(string(blueprint),
			"post_breakout:\n      targets:\n      - {id: rail0, bdf: '0000:03:00.0'",
			"post_breakout:\n      targets:\n      - {id: rail0, bdf: '0000:05:00.0'", 1)
		Expect(k8sClient.Update(ctx, cm)).To(Succeed())
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(params)})
		Expect(err).NotTo(HaveOccurred())
		good := fetch().Status.TargetMapByHost[nodes[0].Name]
		Expect(meta.IsStatusConditionTrue(good.Conditions, planResolved)).To(BeTrue())
		r.discover = func(context.Context) (device.Inventory, error) {
			inventory := planTestInventory()
			inventory.Issues = []device.DiscoveryIssue{{DeviceID: "0000:05:00", PCI: "0000:05:00.0", Err: errors.New("post-breakout ASIC unreadable")}}
			return inventory, nil
		}
		_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(params)})
		Expect(err).NotTo(HaveOccurred())
		failed := fetch().Status.TargetMapByHost[nodes[0].Name]
		Expect(failed.TargetMap).To(Equal(good.TargetMap))
		Expect(meta.IsStatusConditionFalse(failed.Conditions, planResolved)).To(BeTrue())
		Expect(meta.FindStatusCondition(failed.Conditions, planResolved).Message).NotTo(BeEmpty())
	})
	It("does not use a missing candidate to choose between alternative authored maps", func() {
		r.discover = func(context.Context) (device.Inventory, error) {
			inventory := planTestInventory()
			inventory.Issues = []device.DiscoveryIssue{{DeviceID: "0000:05:00", PCI: "0000:05:00.0", Err: errors.New("read failed")}}
			return inventory, nil
		}
		alternative := `targetMaps:
  omitted.yaml:
    schema_version: 1
    platform_type: test
    pre_breakout:
      targets:
      - {id: other, bdf: '0000:05:00.0', device_id: '0x1023', role: ew, rail: 0}
`
		data := []byte(strings.Replace(string(blueprint), "targetMaps:\n", alternative, 1))
		_, err := r.resolve(ctx, params.Spec, data)
		Expect(err).To(HaveOccurred())
	})
	It("cleans membership even when its own node is deselected, and rejects old node incarnations", func() {
		Expect(r.publish(ctx, params, resolved(0))).To(Succeed())
		old := resolved(0)
		Expect(k8sClient.Delete(ctx, &nodes[0])).To(Succeed())
		replacement := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodes[0].Name, Labels: nodes[0].Labels}}
		Expect(k8sClient.Create(ctx, &replacement)).To(Succeed())
		nodes[0] = replacement
		Expect(r.publish(ctx, params, old)).NotTo(Succeed())
		Expect(r.publish(ctx, params, resolved(0))).To(Succeed())
		Expect(fetch().Status.TargetMapByHost[nodes[0].Name].NodeUID).To(Equal(replacement.UID))
		nodes[0].Labels["enabled"] = "false"
		Expect(k8sClient.Update(ctx, &nodes[0])).To(Succeed())
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(params)})
		Expect(err).NotTo(HaveOccurred())
		Expect(fetch().Status.TargetMapByHost).NotTo(HaveKey(nodes[0].Name))
		nodes[1].Labels["enabled"] = "false"
		Expect(k8sClient.Update(ctx, &nodes[1])).To(Succeed())
		_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(params)})
		Expect(err).NotTo(HaveOccurred())
		Expect(fetch().Status.TargetMapByHost).To(BeEmpty())
		Expect(meta.FindStatusCondition(fetch().Status.Conditions, planResolved).Reason).To(Equal("NoMatchingNodes"))
	})
	It("rejects results captured before a spec or ConfigMap payload change", func() {
		Expect(r.publish(ctx, params, resolved(0))).To(Succeed())
		cm.Data[blueprintDataKey] += "\n# edited without a plan generation change\n"
		Expect(k8sClient.Update(ctx, cm)).To(Succeed())
		Expect(r.publish(ctx, params, resolved(0))).NotTo(Succeed())
		updated := fetch()
		updated.Spec.TargetMap = explicitPlanTestTargetMap()
		Expect(k8sClient.Update(ctx, updated)).To(Succeed())
		result := resolved(0)
		result.digest = blueprintDigest([]byte(cm.Data[blueprintDataKey]))
		Expect(r.publish(ctx, params, result)).To(MatchError(ContainSubstring("plan changed during discovery")))
	})
	It("preserves explicit target-map indices and opaque JSON during conversion", func() {
		var targetMap dmsv1.TargetMap
		Expect(json.Unmarshal([]byte(`{
			"schema_version":1,
			"platform_type":"test",
			"defaults":{"nested":{"id":9007199254740993,"flag":false}},
			"pre_breakout":{"targets":[{"rail":0}],"devices":[{"extensions":[null,18446744073709551615]}]},
			"runtime":{"explicitNull":null}
		}`), &targetMap)).To(Succeed())
		options, err := planBuildOptions(dmsv1.DMSPlanSpec{TargetMap: &targetMap})
		Expect(err).NotTo(HaveOccurred())
		Expect(options.TargetMap.PostBreakout).To(BeNil())
		Expect(options.TargetMap.PreBreakout.Targets[0].Rail).To(Equal(ptr.To(0)))
		Expect(options.TargetMap.PreBreakout.Targets[0].Plane).To(BeNil())
		Expect(options.TargetMap.PreBreakout.Devices[0]["extensions"]).To(Equal([]any{nil, json.Number("18446744073709551615")}))
		Expect(options.TargetMap.Defaults["nested"]).To(Equal(map[string]any{"id": json.Number("9007199254740993"), "flag": false}))
		Expect(options.TargetMap.Runtime).To(HaveKeyWithValue("explicitNull", BeNil()))
		_, err = planBuildOptions(dmsv1.DMSPlanSpec{TargetMap: &dmsv1.TargetMap{}})
		Expect(err).To(MatchError(ContainSubstring("explicit target map requires schema_version")))
	})
	It("passes declaration strings unchanged and lets the real compiler preserve their types", func() {
		params.Spec.Parameters = map[string]string{
			"value": "0", "large": "9007199254740993", "flag": "false", "text": "001", "mode": "0",
			"planes": "1", "overlay": "false", "SP_XGS": "false",
		}
		options, err := planBuildOptions(params.Spec)
		Expect(err).NotTo(HaveOccurred())
		Expect(options.Parameters).To(Equal(map[string]any{
			"value": "0", "large": "9007199254740993", "flag": "false", "text": "001", "mode": "0",
			"planes": "1", "overlay": "false", "SP_XGS": "false",
		}))
		b, err := plan.Load(blueprint)
		Expect(err).NotTo(HaveOccurred())
		compiled, err := plan.Build(ctx, b, planTestInventory().Devices, options)
		Expect(err).NotTo(HaveOccurred())
		Expect(compiled.Info().Parameters).To(SatisfyAll(HaveKeyWithValue("value", 0), HaveKeyWithValue("large", int(9007199254740993)),
			HaveKeyWithValue("flag", false), HaveKeyWithValue("text", "001"), HaveKeyWithValue("mode", 0),
			HaveKeyWithValue("planes", 1), HaveKeyWithValue("overlay", false), HaveKeyWithValue("SP_XGS", false)))
		options.Parameters["text"] = ""
		compiled, err = plan.Build(ctx, b, planTestInventory().Devices, options)
		Expect(err).NotTo(HaveOccurred())
		Expect(compiled.Info().Parameters["text"]).To(Equal(""))
		options.Parameters["unknown"] = "true"
		_, err = plan.Build(ctx, b, planTestInventory().Devices, options)
		Expect(err).To(HaveOccurred())
	})
})
