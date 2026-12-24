#!/usr/bin/env bash
# Chart check: release.yml publishes the chart of the CRDs and the chart of the connector with the
# release version.
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"

fail=0
bad() { echo "chart: $*" >&2; fail=1; }

# release.yml publishes both charts with the same version, and both package with it.
rel=.github/workflows/release.yml
grep -Eq '^ *for chart in any-agents-matrix-connector-crds any-agents-matrix-connector; do$' "$rel" || bad "release.yml must publish both charts in one loop"
[ "$(grep -Ec 'helm package ' "$rel")" = 1 ] && [ "$(grep -Ec 'helm push ' "$rel")" = 1 ] || bad "release.yml must package and push every chart with the same commands (one version)"
grep -Fq -- '--version "$version" --app-version "$version"' "$rel" || bad "release.yml must give each chart the release version as version and appVersion"
[ "$fail" = 0 ] && echo "chart ok"
exit "$fail"
