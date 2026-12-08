<!-- Copyright 2026 NVIDIA CORPORATION & AFFILIATES -->

# Shared DMS plan API

The shared `DMSPlanParams` kind is namespaced (`dms.nvidia.com/v1alpha1`).
Its `blueprintRef` names a same-namespace ConfigMap containing structured YAML
in `data["blueprint.yaml"]`. Spectrum-X Operator installs its CRD and will own
host target-map reconciliation. The schema comes from GitLab dms-blueprints-lib
revision `4f00c0b5b6f9529c98c3cc1d65a52807d5a9bf47`, `lib/api`.

NCO references the plan with `spec.planRef: {namespace: ..., name: ...}` on
NicConfigurationTemplate; NicDevice.configuration carries the same reference.
SpectrumXRailPoolConfig references a plan in its own namespace with
`spec.dmsPlanParamsRef`.

During the API-only stage, pool manifests must include `dmsPlanParamsRef: ""`.
Admission rejects a missing field or a nonempty reference. The dependent library
integration enables named plan references.
