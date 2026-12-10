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
	"k8s.io/apimachinery/pkg/types"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	metadataNameField = "metadata.name"
	podNodeNameField  = "spec.nodeName"
)

// FlowControllerCacheOptions scopes per-node informers and trims cached Node objects.
func FlowControllerCacheOptions(nodeName string, ownPod types.NamespacedName) cache.Options {
	byObject := make(map[client.Object]cache.ByObject, 3)
	AddFlowControllerCacheObjects(byObject, nodeName, ownPod)
	return cache.Options{ByObject: byObject}
}

// AddFlowControllerCacheObjects configures node-scoped selectors for SriovNetworkNodeState and Pod,
// and trims Node objects in cache while keeping cluster-wide Node labels for aggregateSyncStatus.
func AddFlowControllerCacheObjects(
	byObject map[client.Object]cache.ByObject,
	nodeName string,
	ownPod types.NamespacedName,
) {
	byObject[&corev1.Node{}] = cache.ByObject{
		Transform: trimNodeForCache,
	}

	if nodeName != "" {
		byObject[&sriovv1.SriovNetworkNodeState{}] = cache.ByObject{
			Field: fields.OneTermEqualSelector(metadataNameField, nodeName),
		}
	}

	var podSelector cache.ByObject
	if ownPod.Namespace != "" {
		podSelector.Namespaces = map[string]cache.Config{
			ownPod.Namespace: {},
		}
	}
	podFields := fields.Set{}
	if ownPod.Name != "" {
		podFields[metadataNameField] = ownPod.Name
	}
	if nodeName != "" {
		podFields[podNodeNameField] = nodeName
	}
	if len(podFields) > 0 {
		podSelector.Field = fields.SelectorFromSet(podFields)
	}
	if podSelector.Namespaces != nil || podSelector.Field != nil {
		byObject[&corev1.Pod{}] = podSelector
	}
}

// trimNodeForCache retains only Node identity and labels because aggregateSyncStatus lists pool
// nodes cluster-wide while the flowcontroller DaemonSet runs under a 128Mi memory limit.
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
