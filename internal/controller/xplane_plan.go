// Copyright 2026 NVIDIA CORPORATION & AFFILIATES
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
	dmsv1 "github.com/Mellanox/dms-lib/api/v1alpha1"
	"github.com/Mellanox/dms-lib/pkg/plan"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/Mellanox/spectrum-x-operator/api/v1alpha2"
)

const (
	patchPortsParam     = "xplane_patch_ports"
	xplaneRuntimeDir    = "/var/run/openvswitch/spectrum-x"
	xplanePersistentDir = "/var/lib/spectrum-x"
)

func xplanePatchNames(railBridge string) (string, string) {
	return "patch-xplane-to-" + railBridge, "patch-" + railBridge + "-to-xplane"
}

var railGroupName = regexp.MustCompile(`^[a-zA-Z0-9_.-]+$`)

// Use the same OVS group IDs as createXPlaneBridges. Verify both ends in a
// single OVSDB transaction before giving XPlane ownership of this topology.
func (r *SpectrumXRailPoolConfigHostFlowsReconciler) xplanePatchPorts(rails []v1alpha2.RailTopology) (map[string]any, error) {
	ports := make(map[string]any)
	var query strings.Builder
	var groups []string
	query.WriteString("ovs-vsctl")
	for _, rail := range rails {
		if len(rail.NicSelector.PfNames) < 2 {
			continue
		}
		if !railGroupName.MatchString(rail.Name) || ports[rail.Name] != nil {
			return nil, fmt.Errorf("invalid or duplicate XPlane group %q", rail.Name)
		}
		bridge := fmt.Sprintf(railBridgeTemplate, rail.Name)
		name, peer := xplanePatchNames(bridge)
		fmt.Fprintf(&query, " -- port-to-br %s -- get Interface %s type options:peer external_ids:xplane-group-id", name, name)
		fmt.Fprintf(&query, " -- port-to-br %s -- get Interface %s type options:peer", peer, peer)
		groups = append(groups, rail.Name)
		ports[rail.Name] = map[string]string{"name": name, "peer": peer}
	}
	if len(ports) == 0 {
		return nil, fmt.Errorf("no multiplane rails for XPlane")
	}
	state, err := r.exec.Execute(query.String())
	if err != nil {
		return nil, fmt.Errorf("read XPlane patch ports: %w", err)
	}
	// port-to-br returns a literal name. get may quote string atoms, e.g.
	// a numeric group ID, even with --bare.
	lines := strings.Split(strings.TrimSuffix(state, "\n"), "\n")
	if len(lines) != 7*len(groups) {
		return nil, fmt.Errorf("unexpected XPlane patch port response: %q", state)
	}
	for _, group := range groups {
		bridge := fmt.Sprintf(railBridgeTemplate, group)
		name, peer := xplanePatchNames(bridge)
		if lines[0] != xplaneBridge || !ovsStringEqual(lines[1], "patch") ||
			!ovsStringEqual(lines[2], peer) || !ovsStringEqual(lines[3], group) ||
			lines[4] != bridge || !ovsStringEqual(lines[5], "patch") || !ovsStringEqual(lines[6], name) {
			return nil, fmt.Errorf("XPlane patch ports do not match the rail bridges or peers for %q: %q", group, lines[:7])
		}
		lines = lines[7:]
	}
	return ports, nil
}

func ovsStringEqual(value, want string) bool {
	return value == want || value == strconv.Quote(want)
}

// A group name alone cannot prove that the pool and the planner assigned
// the same PFs to the rail. Never rewrite a rendered artifact to make it fit.
func checkXplaneTopology(content []byte, rails []v1alpha2.RailTopology) error {
	var cfg struct {
		Interfaces struct {
			Groups map[string]struct {
				Planes    map[string]int `toml:"pfs_plane_map"`
				PatchPort struct {
					Name string
					Peer string
				} `toml:"patch_port"`
			}
		}
	}
	if err := toml.Unmarshal(content, &cfg); err != nil {
		return fmt.Errorf("decode XPlane configuration: %w", err)
	}
	groups := 0
	for _, rail := range rails {
		pfs := rail.NicSelector.PfNames
		if len(pfs) < 2 {
			continue
		}
		groups++
		group := cfg.Interfaces.Groups[rail.Name]
		name, peer := xplanePatchNames(fmt.Sprintf(railBridgeTemplate, rail.Name))
		if group.PatchPort.Name != name || group.PatchPort.Peer != peer {
			return fmt.Errorf("XPlane group %q does not match the verified patch ports", rail.Name)
		}
		planes := group.Planes
		if len(planes) != len(pfs) {
			return fmt.Errorf("XPlane group %q does not match the rail PFs", rail.Name)
		}
		for i, pf := range pfs {
			if plane, found := planes[pf]; !found || plane != len(pfs)*rail.SwPlane+i {
				return fmt.Errorf("XPlane group %q has an inconsistent plane for %q", rail.Name, pf)
			}
		}
	}
	if len(cfg.Interfaces.Groups) != groups {
		return fmt.Errorf("unexpected XPlane interface groups")
	}
	return nil
}

func (r *SpectrumXRailPoolConfigHostFlowsReconciler) compileXplaneContent(ctx context.Context, host *hostPlan, rails []v1alpha2.RailTopology) ([]byte, error) {
	compiled := host.compiled
	// Older profiles render directly. Only bind endpoints when the selected
	// profile declares them, reusing this host's discovery snapshot.
	_, bind := compiled.Info().Parameters[patchPortsParam]
	if bind {
		ports, err := r.xplanePatchPorts(rails)
		if err != nil {
			return nil, err
		}
		options := host.options
		options.Parameters = maps.Clone(options.Parameters)
		options.Parameters[patchPortsParam] = ports
		compiled, err = plan.BuildFromInventory(ctx, host.blueprint, host.inventory, options)
		if err != nil {
			return nil, fmt.Errorf("bind XPlane patch ports: %w", err)
		}
	}
	config, err := compiled.GetServiceConfig("spcx-doca-xplane-boot")
	if err != nil {
		return nil, fmt.Errorf("get xplane service configuration: %w", err)
	}
	switch config.Schema {
	case "dospcx/template/spcx/ra22/xplane/xplane.toml.j2", "dospcx/template/spcx/ra24/xplane/xplane.toml.j2":
	default:
		return nil, fmt.Errorf("unsupported xplane configuration schema %q", config.Schema)
	}
	if config.MediaType != "application/toml" || len(bytes.TrimSpace(config.Content)) == 0 {
		return nil, fmt.Errorf("xplane configuration requires nonempty TOML")
	}
	if bind {
		if err := checkXplaneTopology(config.Content, rails); err != nil {
			return nil, err
		}
	}
	return config.Content, nil
}

// Compile once before configuring the pool. XPlane reuses this snapshot after
// switchdev and the local OVS bridges are ready.
func (r *SpectrumXRailPoolConfigHostFlowsReconciler) poolHostPlan(ctx context.Context, pool *v1alpha2.SpectrumXRailPoolConfig) (*hostPlan, error) {
	params := &dmsv1.DMSPlanParams{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: pool.Namespace, Name: pool.Spec.DMSPlanParamsRef}, params); err != nil {
		return nil, err
	}
	nodes := &corev1.NodeList{}
	if err := r.List(ctx, nodes, client.MatchingLabels(pool.Spec.NodeSelector)); err != nil {
		return nil, err
	}
	local := false
	selector := labels.SelectorFromSet(params.Spec.NodeSelector)
	for _, node := range nodes.Items {
		if !node.DeletionTimestamp.IsZero() {
			continue
		}
		if !selector.Matches(labels.Set(node.Labels)) {
			return nil, fmt.Errorf("DMS plan %s does not select pool node %s", params.Name, node.Name)
		}
		local = local || node.Name == r.nodeName
	}
	if !local {
		return nil, fmt.Errorf("local node %s is not selected by the rail pool", r.nodeName)
	}
	data, err := readBlueprint(ctx, r.Client, params)
	if err != nil {
		return nil, err
	}
	host, err := buildHostPlan(ctx, params.Spec, data, r.discover)
	if err != nil {
		return nil, err
	}
	target, err := host.compiled.TargetMap()
	if err != nil {
		return nil, err
	}
	// A worker-specific default could make daemons alternate the shared
	// SR-IOV pool configuration, triggering repeated maintenance.
	if _, found := target.Defaults["ovs_other_config"]; found {
		return nil, fmt.Errorf("ovs_other_config is pool-wide and cannot be set in target map defaults")
	}

	// Discovery may take minutes. Verify the inputs against the API server
	// before applying a host's result to the shared pool.
	current := &v1alpha2.SpectrumXRailPoolConfig{}
	if err := r.reader.Get(ctx, client.ObjectKeyFromObject(pool), current); err != nil {
		return nil, err
	}
	if current.UID != pool.UID || current.Generation != pool.Generation || !current.DeletionTimestamp.IsZero() {
		return nil, fmt.Errorf("rail pool changed during discovery")
	}
	latest := &dmsv1.DMSPlanParams{}
	if err := r.reader.Get(ctx, client.ObjectKeyFromObject(params), latest); err != nil {
		return nil, err
	}
	if latest.UID != params.UID || latest.Generation != params.Generation || !latest.DeletionTimestamp.IsZero() {
		return nil, planConflict(latest, "plan changed during discovery")
	}
	currentData, err := readBlueprint(ctx, r.reader, latest)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(data, currentData) {
		return nil, planConflict(latest, "blueprint changed during discovery")
	}
	return host, nil
}

// XPlane reads this host-local file at startup.
func (r *SpectrumXRailPoolConfigHostFlowsReconciler) prepareXplaneConfig(ctx context.Context, pool *v1alpha2.SpectrumXRailPoolConfig, host *hostPlan) (string, error) {
	if host == nil {
		return "", nil
	}
	content, err := r.compileXplaneContent(ctx, host, pool.Spec.RailTopology)
	if err != nil {
		return "", err
	}
	dir := xplanePersistentDir
	if _, bind := host.compiled.Info().Parameters[patchPortsParam]; bind {
		// XPlane restores the uplinks in this file at startup. Use the existing
		// OVS runtime mount so kubelet waits for a new file after each boot.
		dir = xplaneRuntimeDir
	}
	path := filepath.Join(dir, "plans", string(pool.UID), "xplane.toml")
	if err := writeXplaneConfig(filepath.Join(r.hostRoot, path), content); err != nil {
		return "", fmt.Errorf("write xplane configuration: %w", err)
	}
	return path, nil
}

// Do not let a fresh pod mount an obsolete topology after this worker
// releases its rails. Running pods retain their existing mounts.
func (r *SpectrumXRailPoolConfigHostFlowsReconciler) removeXplaneConfig(uid types.UID) error {
	for _, dir := range []string{xplaneRuntimeDir, xplanePersistentDir} {
		path := filepath.Join(r.hostRoot, dir, "plans", string(uid), "xplane.toml")
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove obsolete XPlane configuration: %w", err)
		}
	}
	return nil
}

func writeXplaneConfig(path string, content []byte) error {
	current, err := os.ReadFile(path) //nolint:gosec // Fixed operator-owned path; hostRoot is only a test prefix.
	if err == nil && bytes.Equal(current, content) {
		return nil
	}
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".xplane-*.toml")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	if err = file.Chmod(0o644); err == nil {
		_, err = file.Write(content)
	}
	if err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Rename(file.Name(), path); err != nil {
		return err
	}
	directory, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer func() { _ = directory.Close() }()
	return directory.Sync()
}

func (r *SpectrumXRailPoolConfigHostFlowsReconciler) xplanePlanInputToPools(ctx context.Context, object client.Object) []reconcile.Request {
	pools := &v1alpha2.SpectrumXRailPoolConfigList{}
	if err := r.List(ctx, pools, client.InNamespace(object.GetNamespace())); err != nil {
		log.FromContext(ctx).Error(err, "list pools referencing DMS plan")
		return nil
	}
	requests := []reconcile.Request{}
	for _, pool := range pools.Items {
		ref := pool.Spec.DMSPlanParamsRef
		if ref == "" || pool.Spec.UntrustedHost {
			continue
		}
		if node, isNode := object.(*corev1.Node); isNode {
			if labels.SelectorFromSet(pool.Spec.NodeSelector).Matches(labels.Set(node.Labels)) {
				requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&pool)})
			}
			continue
		}
		if _, isPlan := object.(*dmsv1.DMSPlanParams); isPlan {
			if ref != object.GetName() {
				continue
			}
		} else {
			params := &dmsv1.DMSPlanParams{}
			if err := r.Get(ctx, types.NamespacedName{Namespace: pool.Namespace, Name: ref}, params); err != nil {
				log.FromContext(ctx).Error(err, "read referenced DMS plan")
				continue
			}
			if params.Spec.BlueprintRef != object.GetName() {
				continue
			}
		}
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&pool)})
	}
	return requests
}
