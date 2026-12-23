<!-- Copyright 2026 NVIDIA CORPORATION & AFFILIATES -->

# Shared DMS plan API

The shared `DMSPlanParams` kind is namespaced (`dms.nvidia.com/v1alpha1`).
Its `blueprintRef` names a same-namespace ConfigMap containing structured YAML
in `data["blueprint.yaml"]`. Network Operator installs the shared CRD and
reports overlapping node selectors. Spectrum-X Operator resolves the target
map for each host and publishes it in `status.targetMapByHost`.

`spec.parameters` accepts blueprint-declared values as strings. Supply
`planes`, `overlay`, and `SP_XGS` there and quote numeric and boolean values in
YAML. The blueprint declarations determine how the planner interprets those
strings. The former top-level `planes`, `overlay`, and `spxgs` fields have been
removed.

`spec.targetMap` optionally supplies the contents of a blueprint `targetMaps`
entry, including its `schema_version` and `platform_type`. The
[sample](../config/samples/dms_v1alpha1_dmsplanparams.yaml) uses a synthetic
target. Replace it with a real device mapping or omit `spec.targetMap` for
[automatic map selection](dms-plan-params.md#target-map-selection).

SpectrumXRailPoolConfig references a plan in its own namespace with
`spec.dmsPlanParamsRef`.

`dmsPlanParamsRef` is optional. Set it to the name of a same-namespace plan
to use the planner's xplane configuration. When it is omitted or empty, SPX
uses the existing OVS configuration and assumes 26.10.0 compatibility.
Pools with `untrustedHost: true` ignore the reference. NCO selects the same plan by name with
`spec.planRef` on a NicConfigurationTemplate in that namespace.
