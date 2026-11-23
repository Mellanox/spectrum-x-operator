<!-- Copyright 2026 NVIDIA CORPORATION & AFFILIATES -->

# Shared DMS plan API

The shared `DMSPlanParams` kind is namespaced (`dms.nvidia.com/v1alpha1`).
Its `blueprintRef` names a same-namespace ConfigMap containing structured YAML
in `data["blueprint.yaml"]`. Spectrum-X Operator installs its CRD and owns
host target-map reconciliation. The schema comes from GitLab dms-blueprints-lib
revision `b3e704e5073569c306c2ae2bc37afd6732bbf058`, `lib/api`.

`spec.parameters` accepts blueprint-declared values as strings. Supply
`planes`, `overlay`, and `SP_XGS` there and quote numeric and boolean values in
YAML. The blueprint declarations determine how the planner interprets those
strings. The former top-level `planes`, `overlay`, and `spxgs` fields have been
removed.

`spec.targetMap` optionally supplies the contents of a blueprint `targetMaps`
entry, including its `schema_version` and `platform_type`. If omitted, the planner selects the
single authored map matching the discovered devices, narrowed by
`spec.platformType` when supplied. The sample uses a synthetic target that
must be replaced with the intended device mapping before use.
[Sample DMSPlanParams](../config/samples/dms_v1alpha1_dmsplanparams.yaml)
SpectrumXRailPoolConfig references a plan in its own namespace with
`spec.dmsPlanParamsRef`.

Pool manifests must include `dmsPlanParamsRef`. Set it to the name of a
same-namespace plan to use the planner's xplane configuration, or to `""`
to use the existing OVS configuration. NCO selects the same plan by name with
`spec.planRef` on a NicConfigurationTemplate in that namespace.
