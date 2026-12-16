<!-- Copyright 2026 NVIDIA CORPORATION & AFFILIATES -->

# DMS host plan bindings

Each flows daemon reconciles `DMSPlanParams` for its host. It discovers local devices,
compiles a plan through `dms-lib`, and publishes the resolved target map. This
controller does not configure NICs or start services. A rail pool can opt into
library-generated xplane configuration with `spec.dmsPlanParamsRef`; see
[xplane plan configuration](xplane-plan-configuration.md).

## Inputs

Store the structured blueprint in a ConfigMap's `data["blueprint.yaml"]`. It is
YAML with the library's complete blueprint structure, not a base64 tarball.
`blueprintRef` names that ConfigMap in the same namespace:

```yaml
apiVersion: dms.nvidia.com/v1alpha1
kind: DMSPlanParams
metadata:
  name: compute-plan
  namespace: spectrum-x-operator
spec:
  nodeSelector:
    node-role.kubernetes.io/worker: ""
  blueprintRef: compute-blueprint
  profile: SPX_Multiplane
  platformType: gb300
  parameters:
    planes: "2"
    SP_XGS: "false"
```

The controller passes all `parameters` entries as strings to the library with
environment `host-k8s`. The selected blueprint's declarations determine the types
and allowed values of `planes`, `overlay`, `SP_XGS`, and any additional parameters.
Quote parameter values in YAML.

### Target map selection

Host bindings and xplane use the same selection rules on each node.

1. If `spec.targetMap` is set, the planner uses that map. A mismatch with the
   inventory or `spec.platformType` fails resolution.
2. Otherwise the planner uses a unique match from the blueprint's `targetMaps`,
   filtered by `spec.platformType` when set. Multiple matches are an error.
3. If no map matches, the planner assigns one east-west rail per eligible NIC,
   starting at rail 0 in ascending PCI address order. It uses function zero
   for each NIC and derives the planes from the profile and parameters.

Automatic PCI assignment requires complete discovery and a known platform.
Set `spec.platformType` if the profile allows multiple platforms. The planner
uses the blueprint's HCA catalog and the profile's `requires.hca_type` to
select NICs. Supply an explicit map if the cabling requires a different order
or only a subset of eligible NICs should participate.

The library owns blueprint loading, discovery-issue relevance, inventory stage
selection, target resolution, and preparation/runtime compilation. The controller
supplies the full inventory to `plan.BuildFromInventory` and publishes the
compiled plan's `TargetMap`. It does not duplicate the blueprint schema or infer
PF indices from PCI function numbers.

## Status and freshness

`status.targetMapByHost` is keyed by Kubernetes Node name. Each entry records the
Node UID, the plan generation, the SHA256 digest of the exact `blueprint.yaml`
bytes, the target map with its observed inventory stage, and a `Resolved`
condition. `Resolved=True` means bindings compiled successfully; it does not mean
NIC configuration or external services are ready.

On a failed refresh, the previous map remains available for diagnosis but its
host condition becomes `Resolved=False`. Consumers must require the current Node
UID, plan generation, blueprint digest, nonempty inventory stage, and a current
`Resolved=True` condition before using a map. A projected future target is not
evidence that its PCI endpoint currently exists.

The controller watches plan generations, referenced ConfigMaps, and Nodes, and
refreshes discovery every minute. Node status-only updates do not trigger
discovery; identity, label, and deletion changes do. Before publishing it rereads the plan,
blueprint, and node membership. Optimistic conflict retries merge independent
host updates without overwriting another host's result. Deleted, deselected, and
recreated Nodes lose stale entries even when the reconciling daemon's own Node
is not selected. If every daemon is unavailable, cleanup waits for a daemon to
resume.

The aggregate condition is true only when every matching host has current valid
bindings. Hosts can resolve independently while others remain unresolved.
API-server publication failures are returned for normal reconciliation retry.

## Packaging and validation

Install or upgrade Network Operator's `DMSPlanParams` CRD before starting
the Spectrum-X flows daemon. Its controller watches plans at startup, even
when no pool references one. Spectrum-X ships its own rail-pool CRD and the
RBAC needed to read plans and update their status. Controller tests load the
shared schema directly from the pinned `github.com/Mellanox/dms-lib/api` module.

Local discovery requires compatible DOCA tools and schemas, host `/sys`, and host
`/dev` for fwctl discovery. This change does not update the daemon's DOCA base
image. DOCA 3.6 qualification does not establish compatibility with every image.

The established library and API imports use versioned replacements to the
GitLab `dms-blueprints-lib.git/lib`, `lib/api` and `doSpcx` modules in `go.mod`.
The planner is imported as Go
packages; configuration execution uses the installed `dms-cli`. No additional
planner binary is packaged.

Set the GitLab project's CI/CD variable `DMS_LIB_REPOSITORY` to the private
Git repository path in `host/group/project.git` form. The GitLab image jobs
substitute it into the Go module and checksum files in the job checkout.
The existing `GITLAB_USERNAME` and `GITLAB_TOKEN` need read access to that
repository. BuildKit receives those credentials through the `netrc` secret.

When the GitLab mirror receives a `network-operator-*` tag, it publishes
`spectrum-x-operator`
under `nvcr.io/nvstaging/mellanox` with that exact tag for Linux amd64 and arm64.
The tagged checkout supplies the library pins. STIG images retain their separate
tags and scans. GitHub Fork CI handles main branch pushes only.

For a local build, set the same variable and run
`sh hack/resolve-dms-lib-repository.sh` in a disposable checkout before running
Go or Docker. Set `GOPRIVATE` to the repository host for Go, or pass
`--build-arg GOPRIVATE` and `--secret id=netrc,src=/path/to/netrc` to Docker.
The repository placeholder belongs in the committed files.

Controller envtests exercise real Kubernetes status updates, concurrent host
publication, stale inputs, node replacement, discovery failures, parameter
preservation. They do not establish NIC mutation, service
readiness, or hardware qualification.

### Read-only host qualification

On 2026-10-28, the actual reconciler and controller manager were exercised on
both `mevo-carmel-1` workers with DMS 3.6.0078-1, using isolated Kubernetes test
resources and the earlier GitHub library pin. These historical results do not
qualify the current GitLab dependency or final operator revision. Each host resolved its four expected
ConnectX-8 endpoints; Node UID, generation, and blueprint digest matched the
current inputs. Invalid parameters and a malformed blueprint changed both host
conditions and the aggregate condition to false while preserving the exact
previous maps. Restoring the inputs recovered both hosts. Selecting no nodes
removed all entries and reported `NoMatchingNodes`.

This tested real host discovery and Kubernetes watches/status publication. It
did not deploy the complete flows image, configure NICs or services, or reset
hosts. Worker boot IDs remained unchanged. Test managers, resources, and copied
binaries/configuration were removed; all cluster nodes remained Ready with
unchanged scheduling state.
