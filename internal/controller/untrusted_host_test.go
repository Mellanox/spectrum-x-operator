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

	sriovv1 "github.com/k8snetworkplumbingwg/sriov-network-operator/api/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Mellanox/spectrum-x-operator/api/v1alpha2"
)

var _ = Describe("untrustedHost", func() {
	const namespace = "test-ns"

	ctx := context.Background()
	r := &SpectrumXRailPoolConfigHostFlowsReconciler{}
	rt := &v1alpha2.RailTopology{Name: "rail-1", MTU: 9000, CidrPoolRef: "pool"}

	It("generates a SriovNetwork with ipam and meta plugins", func() {
		spec := &v1alpha2.SpectrumXRailPoolConfigSpec{NetworkNamespace: "workloads", UntrustedHost: true, XGS: true}
		n := &sriovv1.SriovNetwork{}
		configureRailNetwork(n, &v1alpha2.SpectrumXRailPoolConfig{ObjectMeta: metav1.ObjectMeta{Namespace: namespace}, Spec: *spec}, rt, railMetaPlugins(rt, true, spec, nil))
		Expect(n.Name).To(Equal("rail-1"))
		Expect(n.Namespace).To(Equal(namespace))
		Expect(n.Spec.ResourceName).To(Equal("rail-1"))
		Expect(n.Spec.NetworkNamespace).To(Equal("workloads"))
		Expect(n.Spec.IPAM).To(ContainSubstring(`"poolName": "pool"`))
		Expect(n.Spec.MetaPluginsConfig).To(ContainSubstring(`"type": "rdma"`))
		Expect(n.Spec.MetaPluginsConfig).To(ContainSubstring(`"type": "vrf"`))
		Expect(n.Spec.MetaPluginsConfig).To(ContainSubstring(`"tc": 96`))
	})

	It("uses legacy eswitch mode without devlink params or bridge in node policies", func() {
		spec := &v1alpha2.SpectrumXRailPoolConfigSpec{UntrustedHost: true}
		for _, hwPLB := range []bool{false, true} {
			p := r.generateSRIOVNetworkNodePolicy(ctx, spec, rt, "rail-1", "rail-1", []string{"eth0"}, 8, hwPLB, namespace)
			Expect(p.Spec.EswitchMode).To(Equal("legacy"))
			Expect(p.Spec.DevlinkParams.Params).To(BeEmpty())
			Expect(p.Spec.Bridge.OVS).To(BeNil())
		}
	})

	It("keeps switchdev mode by default", func() {
		p := r.generateSRIOVNetworkNodePolicy(ctx, &v1alpha2.SpectrumXRailPoolConfigSpec{}, rt, "rail-1", "rail-1", []string{"eth0"}, 8, false, namespace)
		Expect(p.Spec.EswitchMode).To(Equal("switchdev"))
	})

	It("sets RDMA exclusive mode and drops OVS config in the pool config", func() {
		rpc := &v1alpha2.SpectrumXRailPoolConfig{Spec: v1alpha2.SpectrumXRailPoolConfigSpec{UntrustedHost: true}}
		pc := r.generateSRIOVNetworkPoolConfig(ctx, rpc, defaultOvsConfig)
		Expect(pc.Spec.RdmaMode).To(Equal("exclusive"))
		Expect(pc.Spec.OvsHardwareOffloadConfig.OvsConfig).To(BeEmpty())

		rpc.Spec.UntrustedHost = false
		pc = r.generateSRIOVNetworkPoolConfig(ctx, rpc, defaultOvsConfig)
		Expect(pc.Spec.RdmaMode).To(Equal("exclusive"))
		Expect(pc.Spec.OvsHardwareOffloadConfig.OvsConfig).NotTo(BeEmpty())
	})
})
