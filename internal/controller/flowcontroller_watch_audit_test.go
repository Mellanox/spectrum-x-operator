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
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	dmsv1 "github.com/Mellanox/dms-lib/api/v1alpha1"
	"github.com/Mellanox/dms-lib/pkg/device"
	gomock "github.com/golang/mock/gomock"
	sriovv1 "github.com/k8snetworkplumbingwg/sriov-network-operator/api/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/yaml"

	"github.com/Mellanox/spectrum-x-operator/api/v1alpha2"
	"github.com/Mellanox/spectrum-x-operator/pkg/config"
	spxexec "github.com/Mellanox/spectrum-x-operator/pkg/exec"
)

const (
	resCIDRPools       = "cidrpools"
	resConfigMaps      = "configmaps"
	resDaemonSets      = "daemonsets"
	resDMSPlanParams   = "dmsplanparams"
	resNodes           = "nodes"
	resNodePolicies    = "sriovnetworknodepolicies"
	resNodeStates      = "sriovnetworknodestates"
	resPods            = "pods"
	resRailPoolConfigs = "spectrumxrailpoolconfigs"
)

// flowcontrollerClusterResources are kinds whose object count or watch traffic does not grow
// per node on every rollout, or where trimmed cluster-wide labels are required.
var flowcontrollerClusterResources = map[string]string{
	resCIDRPools:       "CIDR pools are per-rail subnet settings",
	resConfigMaps:      "blueprint ConfigMaps are watched for DMS plan inputs",
	resDMSPlanParams:   "DMS plan parameters are per-pool settings",
	resNodes:           "aggregateSyncStatus lists pool nodes by label and cache trims Node payloads",
	resNodePolicies:    "SR-IOV node policies are per-rail settings",
	resRailPoolConfigs: "rail pool configs are cluster-level settings",
}

type flowcontrollerScope struct {
	nodeName         string
	ownPod           types.NamespacedName
	ownDaemonSetName string
}

// apiRequest records one collection LIST or WATCH sent to kube-apiserver.
type apiRequest struct {
	verb, resource, namespace, fieldSelector, labelSelector string
}

func (r apiRequest) String() string {
	return fmt.Sprintf("%s %s namespace=%q fieldSelector=%q labelSelector=%q",
		r.verb, r.resource, r.namespace, r.fieldSelector, r.labelSelector)
}

func requireExactField(rawSelector, field, want string) string {
	selector, err := fields.ParseSelector(rawSelector)
	if err != nil {
		return err.Error()
	}
	if got, found := selector.RequiresExactMatch(field); !found || got != want {
		return "does not select " + field + "=" + want
	}
	return ""
}

// problem explains why a LIST or WATCH violates the flowcontroller scoping contract,
// or returns "" when the request is properly scoped.
func (r apiRequest) problem(scope flowcontrollerScope) string {
	switch r.resource {
	case resNodeStates:
		return requireExactField(r.fieldSelector, metadataNameField, scope.nodeName)
	case resPods:
		if r.namespace != scope.ownPod.Namespace {
			return "does not scope namespace to " + scope.ownPod.Namespace
		}
		if msg := requireExactField(r.fieldSelector, metadataNameField, scope.ownPod.Name); msg != "" {
			return msg
		}
		return requireExactField(r.fieldSelector, podNodeNameField, scope.nodeName)
	case resDaemonSets:
		if r.namespace == "" {
			return requireExactField(r.fieldSelector, metadataNameField, xplaneDaemonSetName)
		}
		if r.namespace != scope.ownPod.Namespace {
			return "does not scope namespace to " + scope.ownPod.Namespace
		}
		if requireExactField(r.fieldSelector, metadataNameField, scope.ownDaemonSetName) == "" ||
			requireExactField(r.fieldSelector, metadataNameField, xplaneDaemonSetName) == "" {
			return ""
		}
		return "does not select " + metadataNameField + "=" + scope.ownDaemonSetName + " or " + xplaneDaemonSetName
	default:
		if _, listed := flowcontrollerClusterResources[r.resource]; !listed {
			return "is not a scoped per-node kind or a listed cluster setting"
		}
		return ""
	}
}

// listOrWatch parses collection GETs. Single-object GETs, subresources, discovery, and writes return false.
func listOrWatch(req *http.Request) (apiRequest, bool) {
	parts := strings.Split(strings.Trim(req.URL.Path, "/"), "/")
	switch {
	case req.Method != http.MethodGet:
		return apiRequest{}, false
	case len(parts) > 2 && parts[0] == "api":
		parts = parts[2:]
	case len(parts) > 3 && parts[0] == "apis":
		parts = parts[3:]
	default:
		return apiRequest{}, false
	}
	namespace := ""
	if len(parts) == 3 && parts[0] == "namespaces" {
		namespace, parts = parts[1], parts[2:]
	}
	if len(parts) != 1 {
		return apiRequest{}, false
	}
	query := req.URL.Query()
	verb := "list"
	if query.Get("watch") == "true" || query.Get("watch") == "1" {
		verb = "watch"
	}
	return apiRequest{
		verb:          verb,
		resource:      parts[0],
		namespace:     namespace,
		fieldSelector: query.Get("fieldSelector"),
		labelSelector: query.Get("labelSelector"),
	}, true
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type requestRecorder struct {
	mu   sync.Mutex
	seen map[apiRequest]bool
}

func (r *requestRecorder) wrap(restConfig *rest.Config) *rest.Config {
	wrapped := rest.CopyConfig(restConfig)
	wrapped.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if request, ok := listOrWatch(req); ok {
				r.mu.Lock()
				r.seen[request] = true
				r.mu.Unlock()
			}
			return next.RoundTrip(req)
		})
	})
	return wrapped
}

func (r *requestRecorder) requests() []apiRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.SortedFunc(maps.Keys(r.seen), func(a, b apiRequest) int {
		return strings.Compare(a.String(), b.String())
	})
}

// waitUntilSettled waits until no new LIST or WATCH appears for quiet so lazy informers are captured.
func (r *requestRecorder) waitUntilSettled(quiet, timeout time.Duration) {
	GinkgoHelper()
	count, changedAt := -1, time.Now()
	Eventually(func() bool {
		if n := len(r.requests()); n != count {
			count, changedAt = n, time.Now()
		}
		return time.Since(changedAt) >= quiet
	}).WithTimeout(timeout).WithPolling(100*time.Millisecond).Should(BeTrue(),
		"flowcontroller kept opening new LIST or WATCH requests")
}

func expectScopedFlowControllerRequests(
	recorder *requestRecorder,
	scope flowcontrollerScope,
	watchedKinds ...string,
) {
	GinkgoHelper()
	recorder.waitUntilSettled(1500*time.Millisecond, 20*time.Second)

	watched := map[string]bool{}
	var problems []string
	for _, request := range recorder.requests() {
		GinkgoWriter.Println(request)
		if request.verb == "watch" {
			watched[request.resource] = true
		}
		if problem := request.problem(scope); problem != "" {
			problems = append(problems, request.String()+": "+problem)
		}
	}
	Expect(problems).To(BeEmpty(), "unscoped LIST or WATCH requests detected")
	Expect(slices.Collect(maps.Keys(watched))).To(ConsistOf(watchedKinds),
		"flowcontroller watched a different set of kinds than expected")
}

// startAuditedFlowController mirrors cmd/flowscontroller/main.go startup through restConfig.
func startAuditedFlowController(
	ctx context.Context,
	restConfig *rest.Config,
	nodeName string,
	ownPod types.NamespacedName,
	execAPI spxexec.API,
) (manager.Manager, *SpectrumXRailPoolConfigHostFlowsReconciler, flowcontrollerScope, func()) {
	GinkgoHelper()
	probeClient, err := client.New(restConfig, client.Options{Scheme: scheme.Scheme})
	Expect(err).NotTo(HaveOccurred())

	ownDSName, err := ResolveFlowControllerDaemonSetName(ctx, probeClient, ownPod)
	Expect(err).NotTo(HaveOccurred())

	skipValidation := true
	mgr, err := ctrl.NewManager(restConfig, ctrl.Options{
		Scheme:                 scheme.Scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Controller:             ctrlconfig.Controller{SkipNameValidation: &skipValidation},
		Cache:                  FlowControllerCacheOptions(nodeName, ownPod),
	})
	Expect(err).NotTo(HaveOccurred())

	planReconciler := NewDMSPlanParamsReconciler(mgr.GetClient(), mgr.GetAPIReader(), nodeName)
	planReconciler.discover = func(context.Context) (device.Inventory, error) { return planTestInventory(), nil }
	Expect(planReconciler.SetupWithManager(mgr)).To(Succeed())

	reconciler := NewSpectrumXRailPoolConfigHostFlowsReconciler(
		mgr.GetClient(),
		mgr.GetScheme(),
		execAPI,
		func(string) string { return sriovv1.ESwithModeSwitchDev },
		nodeName,
	)
	reconciler.ownPod = ownPod
	reconciler.hostRoot = GinkgoT().TempDir()
	reconciler.discover = func(context.Context) (device.Inventory, error) { return planTestInventory(), nil }
	Expect(reconciler.SetupWithManager(mgr, nodeName, make(chan event.GenericEvent))).To(Succeed())

	stopMgr := startScopedTestManager(ctx, mgr)
	scope := flowcontrollerScope{
		nodeName:         nodeName,
		ownPod:           ownPod,
		ownDaemonSetName: ownDSName,
	}
	return mgr, reconciler, scope, stopMgr
}

func newTestDaemonSet(name, namespace string, tolerations []corev1.Toleration) *appsv1.DaemonSet {
	labels := map[string]string{"app": name}
	return &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: appsv1.DaemonSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					Tolerations: tolerations,
					Containers:  []corev1.Container{{Name: "c", Image: "example.com/c:1"}},
				},
			},
		},
	}
}

func deleteRailPoolConfigAndWait(ctx context.Context, c client.Client, rpc *v1alpha2.SpectrumXRailPoolConfig) {
	GinkgoHelper()
	Expect(c.Delete(ctx, rpc)).To(Succeed())
	Eventually(func() bool {
		err := c.Get(ctx, client.ObjectKeyFromObject(rpc), &v1alpha2.SpectrumXRailPoolConfig{})
		return apierrors.IsNotFound(err)
	}, 10*time.Second, 50*time.Millisecond).Should(BeTrue())
}

func assertFlowControllerCacheIsolation(
	ctx context.Context,
	cachedClient client.Client,
	parentDSReader client.Reader,
	namespace, parentDSName, ownPodName, localNodeName string,
) {
	GinkgoHelper()
	allCachedDS := &appsv1.DaemonSetList{}
	Expect(cachedClient.List(ctx, allCachedDS)).To(Succeed())
	Expect(allCachedDS.Items).To(HaveEach(HaveField("ObjectMeta.Name", xplaneDaemonSetName)))

	nsCachedDS := &appsv1.DaemonSetList{}
	Expect(cachedClient.List(ctx, nsCachedDS, client.InNamespace(namespace))).To(Succeed())
	Expect(nsCachedDS.Items).To(ConsistOf(HaveField("ObjectMeta.Name", xplaneDaemonSetName)))

	Expect(parentDSReader).NotTo(BeNil())
	parentDSList := &appsv1.DaemonSetList{}
	Expect(parentDSReader.List(ctx, parentDSList)).To(Succeed())
	Expect(parentDSList.Items).To(ConsistOf(HaveField("ObjectMeta.Name", parentDSName)))

	cachedPods := &corev1.PodList{}
	Expect(cachedClient.List(ctx, cachedPods, client.InNamespace(namespace))).To(Succeed())
	Expect(cachedPods.Items).To(ConsistOf(HaveField("ObjectMeta.Name", ownPodName)))

	cachedStates := &sriovv1.SriovNetworkNodeStateList{}
	Expect(cachedClient.List(ctx, cachedStates, client.InNamespace(namespace))).To(Succeed())
	Expect(cachedStates.Items).To(ConsistOf(HaveField("ObjectMeta.Name", localNodeName)))
}

func createXplaneTestPlan(
	ctx context.Context,
	c client.Client,
	namespace, poolLabelValue string,
	blueprintBytes []byte,
) *dmsv1.DMSPlanParams {
	GinkgoHelper()
	var doc map[string]any
	Expect(yaml.Unmarshal(blueprintBytes, &doc)).To(Succeed())
	const template = "spcx/ra24/xplane/xplane.toml.j2"
	doc["templates"] = map[string]any{template: "operational_mode = \"spx-ra\"\n"}
	features := doc["features"].(map[string]any)["family"].(map[string]any)
	runtimeFeature := features["runtime.yaml"].(map[string]any)
	runtimeFeature["steps"] = append(runtimeFeature["steps"].([]any), map[string]any{
		"type":         "service",
		"service_name": "spcx-doca-xplane-boot",
		"artifacts": []any{map[string]any{
			"template":   template,
			"install_to": "/opt/mellanox/doca/services/xplane/xplane.toml",
		}},
	})
	rendered, err := yaml.Marshal(doc)
	Expect(err).NotTo(HaveOccurred())

	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "audit-blueprint", Namespace: namespace},
		Data:       map[string]string{blueprintDataKey: string(rendered)},
	}
	Expect(c.Create(ctx, cm)).To(Succeed())

	params := &dmsv1.DMSPlanParams{
		ObjectMeta: metav1.ObjectMeta{Name: "audit-plan", Namespace: namespace},
		Spec: dmsv1.DMSPlanSpec{
			BlueprintRef: cm.Name,
			NodeSelector: map[string]string{"spectrumx-pool": poolLabelValue},
		},
	}
	Expect(c.Create(ctx, params)).To(Succeed())
	return params
}

var _ = Describe("Flowcontroller LIST and WATCH request audit", func() {
	const peerNodes = 3

	var (
		directClient   client.Client
		testNS         string
		otherNS        string
		localNodeName  string
		poolLabelValue string
		cidrPoolName   string
		parentDS       *appsv1.DaemonSet
		otherSameNSDS  *appsv1.DaemonSet
		otherNSDS      *appsv1.DaemonSet
		ownPodKey      types.NamespacedName
		recorder       *requestRecorder
	)

	BeforeEach(func() {
		ensureExtraSRIOVCRDsInstalled()

		var err error
		directClient, err = client.New(cfg, client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())

		suffix := rand.String(6)
		testNS = "spx-audit-" + suffix
		otherNS = "spx-audit-other-" + suffix
		localNodeName = "spx-audit-local-" + suffix
		poolLabelValue = "audit-pool-" + suffix
		cidrPoolName = "cidr-" + suffix
		recorder = &requestRecorder{seen: map[apiRequest]bool{}}

		for _, ns := range []string{testNS, otherNS} {
			nsName := ns
			Expect(directClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nsName}})).To(Succeed())
			DeferCleanup(func() {
				_ = directClient.Delete(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nsName}})
			})
		}

		localNode := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:        localNodeName,
				Labels:      map[string]string{"spectrumx-pool": poolLabelValue},
				Annotations: map[string]string{"node-annotation": strings.Repeat("a", 512)},
			},
		}
		Expect(directClient.Create(ctx, localNode)).To(Succeed())
		DeferCleanup(func() {
			_ = directClient.Delete(context.Background(), &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: localNodeName}})
		})

		for i := range peerNodes {
			peerName := fmt.Sprintf("spx-audit-peer-%s-%d", suffix, i)
			peerNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: peerName}}
			Expect(directClient.Create(ctx, peerNode)).To(Succeed())
			DeferCleanup(func() {
				_ = directClient.Delete(context.Background(), &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: peerName}})
			})
			Expect(directClient.Create(ctx, &sriovv1.SriovNetworkNodeState{
				ObjectMeta: metav1.ObjectMeta{Name: peerName, Namespace: testNS},
			})).To(Succeed())
		}

		parentDS = newTestDaemonSet("spectrum-x-flowcontroller", testNS, []corev1.Toleration{{
			Key: "nvidia.com/gpu", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule,
		}})
		Expect(directClient.Create(ctx, parentDS)).To(Succeed())

		otherSameNSDS = newTestDaemonSet("sriov-device-plugin", testNS, nil)
		Expect(directClient.Create(ctx, otherSameNSDS)).To(Succeed())

		otherNSDS = newTestDaemonSet("node-agent", otherNS, nil)
		Expect(directClient.Create(ctx, otherNSDS)).To(Succeed())

		isCtrl := true
		ownPodObj := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "flowcontroller-local",
				Namespace: testNS,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: appsv1.SchemeGroupVersion.String(),
					Kind:       DaemonSet,
					Name:       parentDS.Name,
					UID:        parentDS.UID,
					Controller: &isCtrl,
				}},
			},
			Spec: corev1.PodSpec{
				NodeName:   localNodeName,
				Containers: []corev1.Container{{Name: "fc", Image: "example.com/fc:1"}},
			},
		}
		Expect(directClient.Create(ctx, ownPodObj)).To(Succeed())
		ownPodKey = client.ObjectKeyFromObject(ownPodObj)

		Expect(directClient.Create(ctx, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "peer-pod", Namespace: testNS},
			Spec: corev1.PodSpec{
				NodeName:   localNodeName,
				Containers: []corev1.Container{{Name: "p", Image: "example.com/p:1"}},
			},
		})).To(Succeed())

		cidrPool := &unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "nv-ipam.nvidia.com/v1alpha1",
				"kind":       "CIDRPool",
				"metadata":   map[string]any{"name": cidrPoolName, "namespace": testNS},
				"spec":       map[string]any{"cidr": "2001:db8::/64"},
			},
		}
		Expect(directClient.Create(ctx, cidrPool)).To(Succeed())
	})

	It("sends only scoped LIST and WATCH requests on single-plane reconciliation", func() {
		localState := &sriovv1.SriovNetworkNodeState{
			ObjectMeta: metav1.ObjectMeta{Name: localNodeName, Namespace: testNS},
			Spec:       sriovv1.SriovNetworkNodeStateSpec{Interfaces: sriovv1.Interfaces{{Name: "pf0", NumVfs: 2}}},
		}
		Expect(directClient.Create(ctx, localState)).To(Succeed())
		localState.Status.SyncStatus = string(v1alpha2.SyncStatusSucceeded)
		Expect(directClient.Status().Update(ctx, localState)).To(Succeed())

		rpc := &v1alpha2.SpectrumXRailPoolConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "pool-single", Namespace: testNS},
			Spec: v1alpha2.SpectrumXRailPoolConfigSpec{
				NodeSelector: map[string]string{"spectrumx-pool": poolLabelValue},
				NumVfs:       2,
				RailTopology: []v1alpha2.RailTopology{{
					Name:        "rail-single",
					MTU:         9000,
					CidrPoolRef: cidrPoolName,
					NicSelector: v1alpha2.NicSelector{PfNames: []string{"pf0"}},
				}},
			},
		}
		Expect(directClient.Create(ctx, rpc)).To(Succeed())

		_, _, scope, stopMgr := startAuditedFlowController(ctx, recorder.wrap(cfg), localNodeName, ownPodKey, nil)
		defer stopMgr()

		Eventually(func(g Gomega) {
			got := &v1alpha2.SpectrumXRailPoolConfig{}
			g.Expect(directClient.Get(ctx, client.ObjectKeyFromObject(rpc), got)).To(Succeed())
			g.Expect(got.Status.SyncStatus).To(Equal(v1alpha2.SyncStatusSucceeded))
		}, 10*time.Second, 50*time.Millisecond).Should(Succeed())

		deleteRailPoolConfigAndWait(ctx, directClient, rpc)

		expectScopedFlowControllerRequests(recorder, scope,
			resCIDRPools, resConfigMaps, resDaemonSets, resDMSPlanParams,
			resNodes, resPods, resRailPoolConfigs, resNodePolicies, resNodeStates,
		)
	})

	It("sends only scoped LIST and WATCH requests across multiplane X-Plane deployment, parent updates, and peer suspension", func() {
		schemaPath, err := filepath.Abs("testdata/dms/yang")
		Expect(err).NotTo(HaveOccurred())
		GinkgoT().Setenv("DMS_SCHEMA_PATH", schemaPath)
		blueprintBytes, err := os.ReadFile("testdata/dms/blueprint.yaml")
		Expect(err).NotTo(HaveOccurred())

		workingDir, err := os.Getwd()
		Expect(err).NotTo(HaveOccurred())
		Expect(os.Chdir("../..")).To(Succeed())
		DeferCleanup(func() { Expect(os.Chdir(workingDir)).To(Succeed()) })

		opCfg := config.FromEnv()
		savedCfg := *opCfg
		opCfg.XPlaneRepository = "example.com"
		opCfg.XPlaneImage = "xplane"
		opCfg.XPlaneVersion = "1"
		DeferCleanup(func() { *opCfg = savedCfg })

		mockCtrl := gomock.NewController(GinkgoT())
		defer mockCtrl.Finish()
		execMock := spxexec.NewMockAPI(mockCtrl)
		execMock.EXPECT().Execute(gomock.Any()).Return("", nil).AnyTimes()

		localState := &sriovv1.SriovNetworkNodeState{
			ObjectMeta: metav1.ObjectMeta{Name: localNodeName, Namespace: testNS},
			Spec: sriovv1.SriovNetworkNodeStateSpec{
				Interfaces: sriovv1.Interfaces{{Name: "pf0", NumVfs: 2}, {Name: "pf1", NumVfs: 1}},
			},
		}
		Expect(directClient.Create(ctx, localState)).To(Succeed())
		localState.Status = sriovv1.SriovNetworkNodeStateStatus{
			SyncStatus: string(v1alpha2.SyncStatusSucceeded),
			Interfaces: []sriovv1.InterfaceExt{
				{Name: "pf0", PciAddress: "0000:03:00.0", EswitchMode: sriovv1.ESwithModeSwitchDev},
				{Name: "pf1", PciAddress: "0000:03:00.1", EswitchMode: sriovv1.ESwithModeSwitchDev},
			},
		}
		Expect(directClient.Status().Update(ctx, localState)).To(Succeed())

		rpc := &v1alpha2.SpectrumXRailPoolConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "pool-multiplane", Namespace: testNS},
			Spec: v1alpha2.SpectrumXRailPoolConfigSpec{
				NodeSelector: map[string]string{"spectrumx-pool": poolLabelValue},
				NumVfs:       2,
				RailTopology: []v1alpha2.RailTopology{{
					Name:        "rail-mp",
					MTU:         9000,
					CidrPoolRef: cidrPoolName,
					NicSelector: v1alpha2.NicSelector{PfNames: []string{"pf0", "pf1"}},
				}},
			},
		}
		Expect(directClient.Create(ctx, rpc)).To(Succeed())

		mgr, reconciler, scope, stopMgr := startAuditedFlowController(ctx, recorder.wrap(cfg), localNodeName, ownPodKey, execMock)
		defer stopMgr()

		xplaneKey := types.NamespacedName{Namespace: testNS, Name: xplaneDaemonSetName}
		Eventually(func(g Gomega) {
			gotRPC := &v1alpha2.SpectrumXRailPoolConfig{}
			g.Expect(directClient.Get(ctx, client.ObjectKeyFromObject(rpc), gotRPC)).To(Succeed())
			g.Expect(gotRPC.Status.SyncStatus).To(Equal(v1alpha2.SyncStatusSucceeded))
			xplaneDS := &appsv1.DaemonSet{}
			g.Expect(directClient.Get(ctx, xplaneKey, xplaneDS)).To(Succeed())
			g.Expect(xplaneDS.Spec.Template.Spec.Tolerations).To(Equal(parentDS.Spec.Template.Spec.Tolerations))
		}, 10*time.Second, 50*time.Millisecond).Should(Succeed())

		// Simulate status churn on sibling and cross-namespace DaemonSets alongside a parent toleration update.
		for _, unrelated := range []*appsv1.DaemonSet{otherSameNSDS, otherNSDS} {
			latestUnrelated := &appsv1.DaemonSet{}
			Expect(directClient.Get(ctx, client.ObjectKeyFromObject(unrelated), latestUnrelated)).To(Succeed())
			latestUnrelated.Status.NumberReady = 42
			Expect(directClient.Status().Update(ctx, latestUnrelated)).To(Succeed())
		}

		latestParent := &appsv1.DaemonSet{}
		Expect(directClient.Get(ctx, client.ObjectKeyFromObject(parentDS), latestParent)).To(Succeed())
		latestParent.Spec.Template.Spec.Tolerations = append(latestParent.Spec.Template.Spec.Tolerations, corev1.Toleration{
			Key: "dedicated", Operator: corev1.TolerationOpEqual, Value: "rdma", Effect: corev1.TaintEffectNoSchedule,
		})
		Expect(directClient.Update(ctx, latestParent)).To(Succeed())

		Eventually(func(g Gomega) {
			xplaneDS := &appsv1.DaemonSet{}
			g.Expect(directClient.Get(ctx, xplaneKey, xplaneDS)).To(Succeed())
			g.Expect(xplaneDS.Spec.Template.Spec.Tolerations).To(Equal(latestParent.Spec.Template.Spec.Tolerations))
		}, 10*time.Second, 50*time.Millisecond).Should(Succeed())

		// Simulate a peer suspending xplane-ds and confirm the scoped Owns watch triggers restoration.
		suspendedXplane := &appsv1.DaemonSet{}
		Expect(directClient.Get(ctx, xplaneKey, suspendedXplane)).To(Succeed())
		suspendedXplane.Spec.Template.Spec.Affinity = noXPlaneNodes.DeepCopy()
		Expect(directClient.Update(ctx, suspendedXplane)).To(Succeed())
		Eventually(func(g Gomega) {
			xplaneDS := &appsv1.DaemonSet{}
			g.Expect(directClient.Get(ctx, xplaneKey, xplaneDS)).To(Succeed())
			g.Expect(xplaneDS.Spec.Template.Spec.Affinity).To(BeNil())
		}, 10*time.Second, 50*time.Millisecond).Should(Succeed())

		params := createXplaneTestPlan(ctx, directClient, testNS, poolLabelValue, blueprintBytes)
		Eventually(func(g Gomega) {
			gotPlan := &dmsv1.DMSPlanParams{}
			g.Expect(directClient.Get(ctx, client.ObjectKeyFromObject(params), gotPlan)).To(Succeed())
			g.Expect(meta.IsStatusConditionTrue(gotPlan.Status.TargetMapByHost[localNodeName].Conditions, planResolved)).To(BeTrue())
		}, 10*time.Second, 50*time.Millisecond).Should(Succeed())

		latestRPC := &v1alpha2.SpectrumXRailPoolConfig{}
		Expect(directClient.Get(ctx, client.ObjectKeyFromObject(rpc), latestRPC)).To(Succeed())
		latestRPC.Spec.DMSPlanParamsRef = params.Name
		Expect(directClient.Update(ctx, latestRPC)).To(Succeed())

		Eventually(func(g Gomega) {
			xplaneDS := &appsv1.DaemonSet{}
			g.Expect(directClient.Get(ctx, xplaneKey, xplaneDS)).To(Succeed())
			g.Expect(xplaneDS.Spec.Template.Spec.Containers[0].Args).To(Equal([]string{"--config", "/var/lib/spectrum-x/xplane.toml"}))
		}, 10*time.Second, 50*time.Millisecond).Should(Succeed())

		expectScopedFlowControllerRequests(recorder, scope,
			resCIDRPools, resConfigMaps, resDaemonSets, resDMSPlanParams,
			resNodes, resPods, resRailPoolConfigs, resNodePolicies, resNodeStates,
		)
		assertFlowControllerCacheIsolation(
			ctx, mgr.GetClient(), reconciler.parentDSReader,
			testNS, parentDS.Name, ownPodKey.Name, localNodeName,
		)
		deleteRailPoolConfigAndWait(ctx, directClient, rpc)
	})
})

var _ = DescribeTable("flowcontroller apiRequest problem",
	func(request apiRequest, want string) {
		scope := flowcontrollerScope{
			nodeName:         "node-01",
			ownPod:           types.NamespacedName{Namespace: "operator-ns", Name: "fc-pod-01"},
			ownDaemonSetName: "spectrum-x-flowcontroller",
		}
		Expect(request.problem(scope)).To(Equal(want))
	},
	Entry("own SriovNetworkNodeState",
		apiRequest{resource: resNodeStates, fieldSelector: "metadata.name=node-01"}, ""),
	Entry("unscoped SriovNetworkNodeState",
		apiRequest{resource: resNodeStates}, "does not select metadata.name=node-01"),
	Entry("peer SriovNetworkNodeState",
		apiRequest{resource: resNodeStates, fieldSelector: "metadata.name=node-02"}, "does not select metadata.name=node-01"),
	Entry("own Pod in own namespace",
		apiRequest{
			resource:      resPods,
			namespace:     "operator-ns",
			fieldSelector: "metadata.name=fc-pod-01,spec.nodeName=node-01",
		}, ""),
	Entry("Pods cluster-wide",
		apiRequest{resource: resPods, fieldSelector: "metadata.name=fc-pod-01,spec.nodeName=node-01"},
		"does not scope namespace to operator-ns"),
	Entry("Pods on own node without Pod name",
		apiRequest{resource: resPods, namespace: "operator-ns", fieldSelector: "spec.nodeName=node-01"},
		"does not select metadata.name=fc-pod-01"),
	Entry("Pods with Pod name without nodeName",
		apiRequest{resource: resPods, namespace: "operator-ns", fieldSelector: "metadata.name=fc-pod-01"},
		"does not select spec.nodeName=node-01"),
	Entry("owned xplane-ds DaemonSet across namespaces",
		apiRequest{resource: resDaemonSets, fieldSelector: "metadata.name=xplane-ds"}, ""),
	Entry("own parent DaemonSet in own namespace",
		apiRequest{
			resource:      resDaemonSets,
			namespace:     "operator-ns",
			fieldSelector: "metadata.name=spectrum-x-flowcontroller",
		}, ""),
	Entry("cluster-wide DaemonSets without selector",
		apiRequest{resource: resDaemonSets},
		"does not select metadata.name=xplane-ds"),
	Entry("cluster-wide parent DaemonSet without namespace",
		apiRequest{resource: resDaemonSets, fieldSelector: "metadata.name=spectrum-x-flowcontroller"},
		"does not select metadata.name=xplane-ds"),
	Entry("namespace-only DaemonSets without metadata.name",
		apiRequest{resource: resDaemonSets, namespace: "operator-ns"},
		"does not select metadata.name=spectrum-x-flowcontroller or xplane-ds"),
	Entry("unrelated sibling DaemonSet in own namespace",
		apiRequest{resource: resDaemonSets, namespace: "operator-ns", fieldSelector: "metadata.name=sriov-device-plugin"},
		"does not select metadata.name=spectrum-x-flowcontroller or xplane-ds"),
	Entry("DaemonSets in another namespace",
		apiRequest{resource: resDaemonSets, namespace: "other-ns", fieldSelector: "metadata.name=spectrum-x-flowcontroller"},
		"does not scope namespace to operator-ns"),
	Entry("listed cluster resource",
		apiRequest{resource: resRailPoolConfigs}, ""),
	Entry("unlisted ServiceAccount watch",
		apiRequest{resource: "serviceaccounts", namespace: "operator-ns"},
		"is not a scoped per-node kind or a listed cluster setting"),
	Entry("unlisted SriovNetworkPoolConfig watch",
		apiRequest{resource: "sriovnetworkpoolconfigs", namespace: "operator-ns"},
		"is not a scoped per-node kind or a listed cluster setting"),
)

var _ = DescribeTable("listOrWatch",
	func(method, url string, want apiRequest, wantOK bool) {
		req, err := http.NewRequest(method, url, nil)
		Expect(err).NotTo(HaveOccurred())
		got, ok := listOrWatch(req)
		Expect(ok).To(Equal(wantOK))
		Expect(got).To(Equal(want))
	},
	Entry("cluster list",
		http.MethodGet,
		"https://host/apis/sriovnetwork.openshift.io/v1/sriovnetworknodestates?fieldSelector=metadata.name%3Dnode-01",
		apiRequest{verb: "list", resource: resNodeStates, fieldSelector: "metadata.name=node-01"},
		true),
	Entry("namespaced watch",
		http.MethodGet,
		"https://host/apis/apps/v1/namespaces/operator-ns/daemonsets?fieldSelector=metadata.name%3Dspectrum-x-flowcontroller&watch=true",
		apiRequest{
			verb:          "watch",
			resource:      resDaemonSets,
			namespace:     "operator-ns",
			fieldSelector: "metadata.name=spectrum-x-flowcontroller",
		},
		true),
	Entry("single object GET",
		http.MethodGet,
		"https://host/apis/apps/v1/namespaces/operator-ns/daemonsets/xplane-ds",
		apiRequest{},
		false),
	Entry("status subresource",
		http.MethodGet,
		"https://host/apis/spectrumx.nvidia.com/v1alpha2/namespaces/ns/spectrumxrailpoolconfigs/pool/status",
		apiRequest{},
		false),
	Entry("POST create",
		http.MethodPost,
		"https://host/api/v1/namespaces/ns/events",
		apiRequest{},
		false),
	Entry("API group discovery",
		http.MethodGet,
		"https://host/apis/spectrumx.nvidia.com/v1alpha2",
		apiRequest{},
		false),
)
