#!/usr/bin/env bash
# Fails when the generated files (deepcopy code and CRDs) are not what mise run generate writes.
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"

state() { find api charts/any-agents-matrix-connector-crds -type f \( -name 'zz_generated*' -o -path '*/templates/any-agents.io_*.yaml' \) -print0 | sort -z | xargs -0 shasum; }
before=$(state)
scripts/generate.sh
if [ "$before" != "$(state)" ]; then
  echo "generated files are stale: run mise run generate and commit the result" >&2
  exit 1
fi
echo "generate ok"
