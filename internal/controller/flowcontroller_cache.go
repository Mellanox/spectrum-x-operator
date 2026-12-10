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
	sriovv1 "github.com/k8snetworkplumbingwg/sriov-network-operator/api/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/fields"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	metadataNameField = "metadata.name"
	podNodeNameField  = "spec.nodeName"
)

func FlowControllerCacheOptions(nodeName string) cache.Options {
	byObject := make(map[client.Object]cache.ByObject, 3)
	AddFlowControllerCacheObjects(byObject, nodeName)
	return cache.Options{ByObject: byObject}
}

func AddFlowControllerCacheObjects(byObject map[client.Object]cache.ByObject, nodeName string) {
	byObject[&corev1.Node{}] = cache.ByObject{
		Transform: trimNodeForCache,
	}

	if nodeName == "" {
		return
	}
	byObject[&sriovv1.SriovNetworkNodeState{}] = cache.ByObject{
		Field: fields.OneTermEqualSelector(metadataNameField, nodeName),
	}
	// Keep every Pod on the local node cached for FlowReconciler and stale flow cleanup.
	byObject[&corev1.Pod{}] = cache.ByObject{
		Field: fields.OneTermEqualSelector(podNodeNameField, nodeName),
	}
}

// Keep only Node identity and labels for pool aggregation under the 128Mi pod limit.
func trimNodeForCache(in any) (any, error) {
	switch obj := in.(type) {
	case *corev1.Node:
		stripNodePayload(obj)
		return obj, nil
	case toolscache.DeletedFinalStateUnknown:
		if node, ok := obj.Obj.(*corev1.Node); ok {
			stripNodePayload(node)
			obj.Obj = node
		}
		return obj, nil
	default:
		return in, nil
	}
}

func stripNodePayload(node *corev1.Node) {
	node.Annotations = nil
	node.ManagedFields = nil
	node.Spec = corev1.NodeSpec{}
	node.Status = corev1.NodeStatus{}
}
