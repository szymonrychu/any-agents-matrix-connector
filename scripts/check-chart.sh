#!/usr/bin/env bash
# Chart check: the connector chart lints and renders, with and without network policies, the pod is
# hardened and serves its three ports, and release.yml publishes both charts with the release version.
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"

fail=0
bad() { echo "chart: $*" >&2; fail=1; }

chart=charts/any-agents-matrix-connector
set=(--set operator.url=http://operator.example.com:8080 --set-json 'namespaces=["sessions"]'
  --set-json 'secrets=["matrix-bot","chat-token"]' --set tools.auth.token.value=test-token)
policy=(--set networkPolicy.enabled=true --set 'networkPolicy.gatewayFrom[0].podSelector.matchLabels.app=gateway'
  --set 'networkPolicy.metricsFrom[0].podSelector.matchLabels.app=prometheus')

helm lint --quiet "$chart" "${set[@]}" || bad "helm lint"
helm lint --quiet "$chart" "${set[@]}" "${policy[@]}" || bad "helm lint with network policies"
off=$(helm template amc "$chart" "${set[@]}")
on=$(helm template amc "$chart" "${set[@]}" "${policy[@]}")

# "required" lets an empty list through, and empty resourceNames would open every Secret.
for list in secrets namespaces; do
  helm template amc "$chart" "${set[@]}" --set-json "$list=[]" >/dev/null 2>&1 && bad "an empty $list must be refused"
done
helm template amc "$chart" "${set[@]}" --set networkPolicy.enabled=true >/dev/null 2>&1 && bad "a network policy without gatewayFrom must be refused"

for want in 'runAsNonRoot: true' 'runAsUser: 65532' 'readOnlyRootFilesystem: true' 'allowPrivilegeEscalation: false' \
  'capabilities: {drop: \[ALL\]}' 'type: RuntimeDefault' 'automountServiceAccountToken: false' 'type: Recreate' 'replicas: 1' \
  'containerPort: 8080' 'containerPort: 8081' 'containerPort: 9090' 'path: /healthz, port: metrics' 'path: /readyz, port: metrics'; do
  grep -q -- "$want" <<<"$off" || bad "the chart must render: $want"
done
grep -q '^kind: NetworkPolicy$' <<<"$off" && bad "a NetworkPolicy without networkPolicy.enabled"
for want in '^kind: NetworkPolicy$' 'port: 8080, protocol' 'port: 8081, protocol' 'port: 9090, protocol' 'any-agents.io/role: agent'; do
  grep -q -- "$want" <<<"$on" || bad "with network policies the chart must render: $want"
done

# release.yml publishes both charts with the same version, and both package with it.
rel=.github/workflows/release.yml
grep -Eq '^ *for chart in any-agents-matrix-connector-crds any-agents-matrix-connector; do$' "$rel" || bad "release.yml must publish both charts in one loop"
[ "$(grep -Ec 'helm package ' "$rel")" = 1 ] && [ "$(grep -Ec 'helm push ' "$rel")" = 1 ] || bad "release.yml must package and push every chart with the same commands (one version)"
grep -Fq -- '--version "$version" --app-version "$version"' "$rel" || bad "release.yml must give each chart the release version as version and appVersion"
[ "$fail" = 0 ] && echo "chart ok"
exit "$fail"
