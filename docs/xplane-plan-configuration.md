<!-- Copyright 2026 NVIDIA CORPORATION & AFFILIATES -->

# Plan-sourced xplane configuration

Set `SpectrumXRailPoolConfig.spec.dmsPlanParamsRef` to a DMSPlanParams in the pool's namespace. Its selector must cover every pool node. The structured blueprint must select the `spcx-doca-xplane-boot` service and a supported ra22 or ra24 TOML artifact for `host-k8s`.

The xplane plan uses the referenced resource's string `parameters` and optional explicit `targetMap` with local inventory. The same build options are used for host binding resolution. See [DMS host plan bindings](dms-plan-params.md#inputs).

Before creating rail bridges, SPX compiles the plan with the local inventory. When the selected profile supplies `ovs_other_config`, SPX uses that string map as the base for `SriovNetworkPoolConfig.spec.ovsHardwareOffloadConfig.otherConfig`. Set `SpectrumXRailPoolConfig.spec.ovsConfig` to add or override individual keys. Profiles that omit the parameter and pools without a plan keep the built-in defaults. Because the pool is shared, SPX rejects `ovs_other_config` in host-specific target map defaults. Changing them can cause the SR-IOV operator to drain and reboot workers.

After the PFs enter switchdev mode and SPX creates the OVS bridges, profiles that declare `xplane_patch_ports` receive a local map keyed by the OVS rail group ID. The operator verifies bridge membership and reciprocal peers and uses the same inventory to render XPlane. The rendered groups must match the multiplane rails, including the verified patch pairs, PF names and plane IDs. The patch pairs stay local to the host and never enter DMSPlanParams or its target map.

For plan-backed rails SPX waits for SR-IOV to succeed and checks live eSwitch mode on each PF. A previous boot's SR-IOV status can still list switchdev interfaces. Patch-port profiles write the rendered TOML unchanged under `/var/run/openvswitch/spectrum-x/plans/<pool-uid>/xplane.toml` on the host. This requires the OVS runtime directory to be cleared on reboot. The required file mount keeps XPlane from restoring stale uplinks before the new boot's bridges are ready.

XPlane still reads `--config /var/lib/spectrum-x/xplane.toml` inside the container. Older profiles retain `/var/lib/spectrum-x/plans/<pool-uid>/xplane.toml` on the host and can leave interface discovery to OVSDB. Pools without a reference retain the existing DaemonSet arguments.

Configuration is read at xplane startup. Reconciliation updates the host file atomically, but does not restart running pods or claim live reload. A new pod with a fresh hostPath mount reads the current file. Restarting a process inside an existing container may continue to see the old mounted inode. Reload behavior has not been established for the release image. An invalid plan, missing service artifact or write failure returns an error before the shared DaemonSet is changed. There is no cross-host staging or readiness protocol; the existing DaemonSet and its rolling update strategy remain the service lifecycle. On first enablement, the shared DaemonSet may roll a peer before that peer has written its file. Its replacement pod then waits on the required File mount, which can temporarily reduce availability. This matches the scope of an ordinary DaemonSet change, not a zero-disruption guarantee.

The release baseline is Network Operator v26.10.0-rc.3 with xplane image `nvcr.io/nvstaging/doca/xplane:3.6.0057`. A previous version of this PR was qualified on mevo-carmel with an immutable bundle and per-host receipts. That result does not qualify this reduced delivery path or live configuration changes. It also does not establish that config-supplied interface topology is equivalent to OVSDB-derived topology.
