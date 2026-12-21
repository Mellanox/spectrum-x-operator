// Copyright 2026 NVIDIA CORPORATION & AFFILIATES
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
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
	"sigs.k8s.io/yaml"

	"github.com/Mellanox/spectrum-x-operator/api/v1alpha2"
)

const (
	patchPortsParam     = "xplane_patch_ports"
	xplaneRuntimeDir    = "/var/run/openvswitch/spectrum-x"
	xplanePersistentDir = "/var/lib/spectrum-x"
	roceToSKnobPath     = "/nvidia/roce/tos"
	tcMappingKnobPrefix = "/nvidia/qos/ets/tc-mapping/"
)

type planRDMAQoS struct {
	tos       *int
	tc        *int
	paramKeys []string
}

type blueprintStep struct {
	Type      string         `json:"type"`
	Path      string         `json:"path"`
	Condition string         `json:"condition"`
	Values    map[string]any `json:"values"`
}

type blueprintFeature struct {
	Name           string `json:"name"`
	Stage          string `json:"stage"`
	Condition      string `json:"condition"`
	RequiredParams map[string]struct {
		Default any `json:"default"`
	} `json:"required_params"`
	Steps []blueprintStep `json:"steps"`
}

type blueprintProfile struct {
	Name     string              `json:"name"`
	Extends  string              `json:"extends"`
	Defaults map[string]any      `json:"defaults"`
	Stages   map[string][]string `json:"stages"`
}

type blueprintQoSDoc struct {
	Profiles map[string]blueprintProfile `json:"profiles"`
	Features struct {
		Common map[string]blueprintFeature `json:"common"`
		Family map[string]blueprintFeature `json:"family"`
	} `json:"features"`
}

func extractPlanRDMAQoS(data []byte, info plan.PlanInfo) (planRDMAQoS, error) {
	if !bytes.Contains(data, []byte(roceToSKnobPath)) && !bytes.Contains(data, []byte(tcMappingKnobPrefix)) {
		return planRDMAQoS{}, nil
	}
	var doc blueprintQoSDoc
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return planRDMAQoS{}, fmt.Errorf("parse blueprint for RDMA QoS: %w", err)
	}

	chain, features, defaults := resolveBlueprintProfile(&doc, info.Profile)
	condNS := map[string]any{
		"params":   info.Parameters,
		"defaults": defaults,
	}

	var result planRDMAQoS
	for i := len(chain) - 1; i >= 0; i-- {
		for _, featName := range chain[i].Stages["configure"] {
			feat, ok := features[featName]
			if !ok || (feat.Stage != "" && feat.Stage != "configure") {
				continue
			}
			if err := result.applyQoSFeature(featName, feat, condNS, info.Parameters); err != nil {
				return planRDMAQoS{}, err
			}
		}
	}
	return result, nil
}

func blueprintItemName(name, key string) string {
	if name != "" {
		return name
	}
	return strings.TrimSuffix(strings.TrimSuffix(key, ".yaml"), ".yml")
}

func resolveBlueprintProfile(doc *blueprintQoSDoc, profileName string) ([]blueprintProfile, map[string]blueprintFeature, map[string]any) {
	profiles := make(map[string]blueprintProfile, len(doc.Profiles))
	for k, p := range doc.Profiles {
		profiles[blueprintItemName(p.Name, k)] = p
	}
	features := make(map[string]blueprintFeature, len(doc.Features.Common)+len(doc.Features.Family))
	for _, group := range []map[string]blueprintFeature{doc.Features.Common, doc.Features.Family} {
		for k, f := range group {
			features[blueprintItemName(f.Name, k)] = f
		}
	}

	var chain []blueprintProfile
	for cur, visited := profileName, map[string]bool{}; cur != "" && !visited[cur]; {
		visited[cur] = true
		p, ok := profiles[cur]
		if !ok {
			break
		}
		chain = append(chain, p)
		cur = p.Extends
	}

	defaults := make(map[string]any)
	for i := len(chain) - 1; i >= 0; i-- {
		for _, featName := range chain[i].Stages["configure"] {
			if feat, ok := features[featName]; ok {
				for k, decl := range feat.RequiredParams {
					if decl.Default != nil {
						defaults[k] = decl.Default
					}
				}
			}
		}
		maps.Copy(defaults, chain[i].Defaults)
	}
	return chain, features, defaults
}

func (q *planRDMAQoS) recordParam(name string) {
	if name != "" && !slices.Contains(q.paramKeys, name) {
		q.paramKeys = append(q.paramKeys, name)
	}
}

func (q *planRDMAQoS) recordCondParams(cond string) {
	for _, m := range condParamPattern.FindAllStringSubmatch(cond, -1) {
		q.recordParam(m[1])
	}
}

func (q *planRDMAQoS) applyKnobValue(raw any, dst **int, field string, params map[string]any) error {
	if raw == nil {
		return nil
	}
	if s, ok := raw.(string); ok && strings.HasPrefix(s, "@params.") {
		name := strings.TrimPrefix(s, "@params.")
		q.recordParam(name)
		val, exists := params[name]
		if !exists || val == nil {
			return fmt.Errorf("RDMA QoS %s references unset parameter %q", field, name)
		}
		v, ok := asInt(val)
		if !ok {
			return fmt.Errorf("RDMA QoS %s parameter %q has non-integer value %v", field, name, val)
		}
		*dst = &v
		return nil
	}
	v, ok := asInt(raw)
	if !ok {
		return fmt.Errorf("RDMA QoS %s has non-integer value %v", field, raw)
	}
	*dst = &v
	return nil
}

func (q *planRDMAQoS) applyQoSFeature(featName string, feat blueprintFeature, condNS, params map[string]any) error {
	var qosSteps []blueprintStep
	for _, step := range feat.Steps {
		if step.Type == "knob" && (step.Path == roceToSKnobPath || strings.HasPrefix(step.Path, tcMappingKnobPrefix)) {
			qosSteps = append(qosSteps, step)
			q.recordCondParams(step.Condition)
		}
	}
	if len(qosSteps) == 0 {
		return nil
	}
	q.recordCondParams(feat.Condition)
	if feat.Condition != "" {
		active, err := evalBlueprintCondition(feat.Condition, condNS)
		if err != nil {
			return fmt.Errorf("feature %q condition: %w", featName, err)
		}
		if !active {
			return nil
		}
	}
	for _, step := range qosSteps {
		if step.Condition != "" {
			active, err := evalBlueprintCondition(step.Condition, condNS)
			if err != nil {
				return fmt.Errorf("feature %q knob %q condition: %w", featName, step.Path, err)
			}
			if !active {
				continue
			}
		}
		if step.Path == roceToSKnobPath {
			if err := q.applyKnobValue(step.Values["value"], &q.tos, step.Path+"/value", params); err != nil {
				return err
			}
		}
		if err := q.applyKnobValue(step.Values["traffic-class"], &q.tc, step.Path+"/traffic-class", params); err != nil {
			return err
		}
	}
	return nil
}

var (
	condParamPattern = regexp.MustCompile(`@params\.(\w+)`)
	condTokenPattern = regexp.MustCompile(`"(?:\\.|[^"\\])*"|'((?:\\.|[^'\\])*)'|@(\w+(?:\.\w+)+)|\b(?:and|or|not|True|False)\b`)
)

func translateBlueprintCondition(condition string) string {
	return condTokenPattern.ReplaceAllStringFunc(condition, func(tok string) string {
		switch {
		case strings.HasPrefix(tok, `"`):
			return tok
		case strings.HasPrefix(tok, `'`):
			return strconv.Quote(tok[1 : len(tok)-1])
		case strings.HasPrefix(tok, "@"):
			return tok[1:]
		case tok == "and":
			return "&&"
		case tok == "or":
			return "||"
		case tok == "not":
			return "!"
		case tok == "True":
			return "true"
		case tok == "False":
			return "false"
		default:
			return tok
		}
	})
}

func evalBlueprintCondition(condition string, ns map[string]any) (bool, error) {
	parsed, err := parser.ParseExpr(translateBlueprintCondition(condition))
	if err != nil {
		return false, fmt.Errorf("parse condition %q: %w", condition, err)
	}
	val, ok := evalCondExpr(fixNotPrecedence(parsed), ns)
	if !ok {
		return false, fmt.Errorf("evaluate condition %q: unsupported expression", condition)
	}
	b, ok := val.(bool)
	if !ok {
		return false, fmt.Errorf("condition %q did not evaluate to bool: %T", condition, val)
	}
	return b, nil
}

// fixNotPrecedence lowers unary `!` below comparisons so Python-style
// `not a == b` evaluates as `!(a == b)` instead of Go's `(!a) == b`.
func fixNotPrecedence(node ast.Expr) ast.Expr {
	switch n := node.(type) {
	case *ast.ParenExpr:
		n.X = fixNotPrecedence(n.X)
	case *ast.UnaryExpr:
		n.X = fixNotPrecedence(n.X)
	case *ast.BinaryExpr:
		n.X = fixNotPrecedence(n.X)
		n.Y = fixNotPrecedence(n.Y)
		if n.Op != token.LAND && n.Op != token.LOR {
			if u, ok := n.X.(*ast.UnaryExpr); ok && u.Op == token.NOT {
				n.X = u.X
				return &ast.UnaryExpr{Op: token.NOT, X: fixNotPrecedence(n)}
			}
		}
	}
	return node
}

func evalCondExpr(node ast.Expr, ns map[string]any) (any, bool) {
	switch n := node.(type) {
	case *ast.ParenExpr:
		return evalCondExpr(n.X, ns)
	case *ast.UnaryExpr:
		v, ok := evalCondExpr(n.X, ns)
		if !ok {
			return nil, false
		}
		if n.Op == token.NOT {
			b, ok := v.(bool)
			return !b, ok
		}
		if n.Op == token.SUB {
			if i, ok := asInt(v); ok {
				return -i, true
			}
		}
	case *ast.BinaryExpr:
		if n.Op == token.LAND || n.Op == token.LOR {
			lv, ok := evalCondExpr(n.X, ns)
			lb, bok := lv.(bool)
			if !ok || !bok {
				return nil, false
			}
			if (n.Op == token.LAND && !lb) || (n.Op == token.LOR && lb) {
				return lb, true
			}
			return evalCondExpr(n.Y, ns)
		}
		lv, lok := evalCondExpr(n.X, ns)
		rv, rok := evalCondExpr(n.Y, ns)
		if !lok || !rok {
			return nil, false
		}
		return compareCondValues(lv, rv, n.Op)
	case *ast.Ident:
		switch n.Name {
		case "true":
			return true, true
		case "false":
			return false, true
		case "None", "nil":
			return nil, true
		default:
			v, ok := ns[n.Name]
			return v, ok
		}
	case *ast.SelectorExpr:
		base, ok := evalCondExpr(n.X, ns)
		if !ok {
			return nil, false
		}
		if m, ok := base.(map[string]any); ok {
			return m[n.Sel.Name], true
		}
	case *ast.BasicLit:
		switch n.Kind {
		case token.INT:
			i, err := strconv.Atoi(n.Value)
			return i, err == nil
		case token.STRING:
			s, err := strconv.Unquote(n.Value)
			return s, err == nil
		}
	}
	return nil, false
}

func compareCondValues(left, right any, op token.Token) (bool, bool) {
	if li, lok := asInt(left); lok {
		if ri, rok := asInt(right); rok {
			switch op {
			case token.EQL:
				return li == ri, true
			case token.NEQ:
				return li != ri, true
			case token.LSS:
				return li < ri, true
			case token.LEQ:
				return li <= ri, true
			case token.GTR:
				return li > ri, true
			case token.GEQ:
				return li >= ri, true
			}
		}
	}
	switch op {
	case token.EQL:
		return reflect.DeepEqual(left, right), true
	case token.NEQ:
		return !reflect.DeepEqual(left, right), true
	}
	return false, false
}

func asInt(raw any) (int, bool) {
	switch v := raw.(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case int32:
		return int(v), true
	case float64:
		if float64(int(v)) == v {
			return int(v), true
		}
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return int(n), true
		}
	case string:
		if n, err := strconv.Atoi(v); err == nil {
			return n, true
		}
	}
	return 0, false
}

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
	// Workers must agree on shared SR-IOV pool and OVSNetwork settings.
	for _, key := range append([]string{"ovs_other_config", "SP_XGS"}, host.rdmaQoS.paramKeys...) {
		if _, found := target.Defaults[key]; found {
			return nil, fmt.Errorf("%s is pool-wide and cannot be set in target map defaults", key)
		}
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
