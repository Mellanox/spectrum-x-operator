// Copyright 2026 NVIDIA CORPORATION & AFFILIATES
// SPDX-License-Identifier: Apache-2.0
package controller

import (
	"github.com/Mellanox/spectrum-x-operator/api/v1alpha2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("DMS plan API admission", func() {
	var pool *v1alpha2.SpectrumXRailPoolConfig

	BeforeEach(func() {
		pool = &v1alpha2.SpectrumXRailPoolConfig{
			TypeMeta:   metav1.TypeMeta{APIVersion: "spectrumx.nvidia.com/v1alpha2", Kind: "SpectrumXRailPoolConfig"},
			ObjectMeta: metav1.ObjectMeta{Name: "dms-api-only", Namespace: "default"},
			Spec: v1alpha2.SpectrumXRailPoolConfigSpec{
				DMSPlanParamsRef: "",
				NumVfs:           8,
				RailTopology: []v1alpha2.RailTopology{{
					Name: "rail0", NicSelector: v1alpha2.NicSelector{PfNames: []string{"eth1"}}, MTU: 9000,
				}},
			},
		}
	})

	It("accepts XGS with an explicitly empty plan reference", func() {
		pool.Spec.XGS = true
		// omitempty drops "" from the typed client, so send it as unstructured.
		obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(pool)
		Expect(err).NotTo(HaveOccurred())
		Expect(unstructured.SetNestedField(obj, "", "spec", "dmsPlanParamsRef")).To(Succeed())
		u := &unstructured.Unstructured{Object: obj}
		Expect(k8sClient.Create(ctx, u, client.DryRunAll)).To(Succeed())
		ref, found, err := unstructured.NestedString(u.Object, "spec", "dmsPlanParamsRef")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue())
		Expect(ref).To(BeEmpty())
		xgs, _, err := unstructured.NestedBool(u.Object, "spec", "xgs")
		Expect(err).NotTo(HaveOccurred())
		Expect(xgs).To(BeTrue())
	})

	It("accepts an omitted plan reference", func() {
		obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(pool)
		Expect(err).NotTo(HaveOccurred())
		Expect(unstructured.NestedFieldNoCopy(obj, "spec", "dmsPlanParamsRef")).To(BeNil())
		Expect(k8sClient.Create(ctx, &unstructured.Unstructured{Object: obj}, client.DryRunAll)).To(Succeed())
	})

	It("accepts a named plan reference", func() {
		pool.Spec.DMSPlanParamsRef = "plan"
		Expect(k8sClient.Create(ctx, pool, client.DryRunAll)).To(Succeed())
	})
})

var _ = Describe("DMSPlanParams schema admission", func() {
	var plan *unstructured.Unstructured

	BeforeEach(func() {
		plan = &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "dms.nvidia.com/v1alpha1",
			"kind":       "DMSPlanParams",
			"metadata":   map[string]any{"name": "dms-plan-schema-test", "namespace": "default"},
			"spec": map[string]any{
				"blueprintRef": "blueprint",
				"nodeSelector": map[string]any{},
				"parameters":   map[string]any{"planes": "2", "overlay": "none", "SP_XGS": "false"},
			},
		}}
	})

	It("accepts string parameters without an explicit target map", func() {
		Expect(k8sClient.Create(ctx, plan, client.DryRunAll)).To(Succeed())
		parameters, found, err := unstructured.NestedStringMap(plan.Object, "spec", "parameters")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue())
		Expect(parameters).To(Equal(map[string]string{"planes": "2", "overlay": "none", "SP_XGS": "false"}))
	})

	It("preserves an explicit target map and its renderer fields", func() {
		targetMap := map[string]any{
			"schema_version": int64(1),
			"platform_type":  "gb300",
			"pre_breakout": map[string]any{
				"targets": []any{map[string]any{"bdf": "0000:03:00.0", "port": int64(1)}},
				"devices": []any{map[string]any{"renderer": map[string]any{"enabled": false}}},
			},
		}
		Expect(unstructured.SetNestedMap(plan.Object, targetMap, "spec", "targetMap")).To(Succeed())
		Expect(k8sClient.Create(ctx, plan, client.DryRunAll)).To(Succeed())
		stored, found, err := unstructured.NestedMap(plan.Object, "spec", "targetMap")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue())
		Expect(stored).To(Equal(targetMap))
	})

	DescribeTable("rejects non-string planner parameter values", func(key string, value any) {
		Expect(unstructured.SetNestedField(plan.Object, value, "spec", "parameters", key)).To(Succeed())
		Expect(k8sClient.Create(ctx, plan, client.DryRunAll)).
			To(MatchError(ContainSubstring("spec.parameters." + key)))
	},
		Entry("numeric planes", "planes", int64(2)),
		Entry("boolean SP_XGS", "SP_XGS", false),
	)
})
