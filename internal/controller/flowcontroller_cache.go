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
	"fmt"
	"time"

	sriovv1 "github.com/k8snetworkplumbingwg/sriov-network-operator/api/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	metadataNameField   = "metadata.name"
	podNodeNameField    = "spec.nodeName"
	xplaneDaemonSetName = "xplane-ds"
	ownerLookupTimeout  = 30 * time.Second
)

// ResolveFlowControllerDaemonSetName returns the controlling DaemonSet name of ownPod,
// or "" when ownPod is unset, absent, or not controlled by an apps/v1 DaemonSet.
func ResolveFlowControllerDaemonSetName(
	ctx context.Context,
	reader client.Reader,
	ownPod types.NamespacedName,
) (string, error) {
	if ownPod.Namespace == "" || ownPod.Name == "" {
		return "", nil
	}
	pod := &corev1.Pod{}
	if err := reader.Get(ctx, ownPod, pod); err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil
		}
		return "", fmt.Errorf("failed to get flowcontroller Pod %s: %w", ownPod, err)
	}
	owner := metav1.GetControllerOf(pod)
	if owner == nil || owner.APIVersion != appsv1.SchemeGroupVersion.String() ||
		owner.Kind != DaemonSet || owner.Name == "" || owner.UID == "" {
		return "", nil
	}
	return owner.Name, nil
}

// ParentDaemonSetCacheOptions scopes a dedicated DaemonSet cache to the controlling flowcontroller DaemonSet.
func ParentDaemonSetCacheOptions(ownPod types.NamespacedName, ownDaemonSetName string) cache.Options {
	var selector cache.ByObject
	if ownPod.Namespace != "" {
		selector.Namespaces = map[string]cache.Config{
			ownPod.Namespace: {},
		}
	}
	if ownDaemonSetName != "" {
		selector.Field = fields.OneTermEqualSelector(metadataNameField, ownDaemonSetName)
	}
	if selector.Namespaces == nil && selector.Field == nil {
		return cache.Options{}
	}
	return cache.Options{
		ByObject: map[client.Object]cache.ByObject{
			&appsv1.DaemonSet{}: selector,
		},
	}
}

// FlowControllerCacheOptions scopes per-node and owned-DaemonSet informers and trims cached Node objects.
func FlowControllerCacheOptions(nodeName string, ownPod types.NamespacedName) cache.Options {
	byObject := make(map[client.Object]cache.ByObject, 4)
	AddFlowControllerCacheObjects(byObject, nodeName, ownPod)
	return cache.Options{ByObject: byObject}
}

// AddFlowControllerCacheObjects configures scoped selectors for SriovNetworkNodeState, Pod, and xplane-ds,
// and trims Node objects in cache while keeping cluster-wide Node labels for aggregateSyncStatus.
func AddFlowControllerCacheObjects(
	byObject map[client.Object]cache.ByObject,
	nodeName string,
	ownPod types.NamespacedName,
) {
	byObject[&corev1.Node{}] = cache.ByObject{
		Transform: trimNodeForCache,
	}
	// Owns(&appsv1.DaemonSet{}) and suspendXPlane only manage xplane-ds across pool namespaces.
	byObject[&appsv1.DaemonSet{}] = cache.ByObject{
		Field: fields.OneTermEqualSelector(metadataNameField, xplaneDaemonSetName),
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
