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

	It("accepts an explicitly empty plan reference", func() {
		Expect(k8sClient.Create(ctx, pool, client.DryRunAll)).To(Succeed())
	})

	It("requires the plan reference field", func() {
		obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(pool)
		Expect(err).NotTo(HaveOccurred())
		unstructured.RemoveNestedField(obj, "spec", "dmsPlanParamsRef")
		Expect(k8sClient.Create(ctx, &unstructured.Unstructured{Object: obj}, client.DryRunAll)).
			To(MatchError(ContainSubstring("spec.dmsPlanParamsRef: Required value")))
	})

	It("rejects a plan reference until library execution is available", func() {
		pool.Spec.DMSPlanParamsRef = "plan"
		Expect(k8sClient.Create(ctx, pool, client.DryRunAll)).
			To(MatchError(ContainSubstring("dmsPlanParamsRef requires DMS library integration")))
	})
})
