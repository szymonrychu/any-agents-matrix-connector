#!/usr/bin/env bash
# Generates the deepcopy code and the CRDs of api/v1alpha1 (controller-gen from mise).
# The CRDs go to the templates of the chart any-agents-matrix-connector-crds.
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"

crds=charts/any-agents-matrix-connector-crds/templates
rm -f "$crds"/any-agents.io_*.yaml
controller-gen object paths=./api/...
controller-gen crd:maxDescLen=0 paths=./api/... output:crd:dir="$crds"
