#!/usr/bin/env bash
# Chart check: exactly one chart; lint and template pass; the rendered Deployment is
# a hardened single replica with the three ports, probes on the metrics port and a
# config checksum; no Secret, Ingress or PersistentVolumeClaim; unknown values fail.
# Needs helm only (no cluster).
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"

# Plugins installed on the machine are not part of the check.
HELM_PLUGINS=$(mktemp -d)
export HELM_PLUGINS
trap 'rm -rf "$HELM_PLUGINS"' EXIT

chart=charts/kagent-matrix-connector
fail=0
bad() { echo "chart: $*" >&2; fail=1; }

n=$(find . -name Chart.yaml -not -path './.git/*' | wc -l | tr -d ' ')
[ "$n" = 1 ] || { echo "want exactly one chart, found $n" >&2; exit 1; }

render() { helm template rel "$chart" --set secretEnv.MATRIX_ACCESS_TOKEN.secretName=matrix --set secretEnv.MATRIX_ACCESS_TOKEN.key=token "$@"; }

helm lint --strict "$chart" --set secretEnv.MATRIX_ACCESS_TOKEN.secretName=matrix --set secretEnv.MATRIX_ACCESS_TOKEN.key=token
out=$(render --set databaseUrl.secretName=db --set databaseUrl.key=url --set env.MATRIX_HOMESERVER=https://matrix.example.com)

has() { grep -Eq -- "$1" <<<"$out" || bad "missing: $2"; }
lacks() { ! grep -Eq -- "$1" <<<"$out" || bad "unexpected: $2"; }

has '^  replicas: 1$' 'replicas: 1'
has '^    type: Recreate$' 'strategy.type: Recreate'
has '^        - name: migrate$' 'init container migrate'
has '^          args: \[migrate\]$' 'init container runs migrate'
has '^  *- name: tools$' 'container port name tools'
has 'containerPort: 8080$' 'container port 8080'
has '^ *- name: page$' 'container port name page'
has 'containerPort: 8081$' 'container port 8081'
has '^ *- name: metrics$' 'container port name metrics'
has 'containerPort: 9090$' 'container port 9090'
# Three Service ports with these names and numbers.
svc=$(helm template rel "$chart" -s templates/service.yaml)
for p in tools:8080 page:8081 metrics:9090; do
  grep -Eq "^ *- name: ${p%%:*}$" <<<"$svc" && grep -Eq "^ *port: ${p##*:}$" <<<"$svc" || bad "Service port ${p%%:*} ${p##*:}"
done
[ "$(grep -Ec '^ *- name: ' <<<"$svc")" = 3 ] || bad "Service must have exactly three ports"
# Probes on 9090.
has 'path: /healthz$' 'liveness probe path /healthz'
has 'path: /readyz$' 'readiness probe path /readyz'
# section TEXT INDENT LINE: the lines of the block that starts at the line LINE with
# INDENT leading spaces, up to the next line indented INDENT or less.
section() {
  awk -v n="$2" -v want="$3" '
    { match($0, /^ */); ind = RLENGTH }
    on && ind <= n { exit }
    !on && ind == n && substr($0, n + 1) == want { on = 1 }
    on { print }
  ' <<<"$1"
}
deploy=$(helm template rel "$chart" -s templates/deployment.yaml --set secretEnv.MATRIX_ACCESS_TOKEN.secretName=matrix --set secretEnv.MATRIX_ACCESS_TOKEN.key=token)
main=$(section "$deploy" 8 '- name: kagent-matrix-connector')
init=$(section "$deploy" 8 '- name: migrate')
[ -n "$main" ] || bad "container kagent-matrix-connector not found"
[ -n "$init" ] || bad "init container migrate not found"
# Each probe on its own: path and port 9090.
for probe in livenessProbe:/healthz readinessProbe:/readyz; do
  blk=$(section "$main" 10 "${probe%%:*}:")
  grep -Eq "^ *path: ${probe##*:}$" <<<"$blk" && grep -Eq '^ *port: 9090$' <<<"$blk" || bad "${probe%%:*} must use ${probe##*:} on port 9090"
done
# Every container, init container included, carries all four settings.
for c in main init; do
  sc=$(section "${!c}" 10 'securityContext:')
  for want in 'runAsNonRoot: true' 'readOnlyRootFilesystem: true' 'allowPrivilegeEscalation: false' 'type: RuntimeDefault'; do
    grep -Eq "^ *${want}$" <<<"$sc" || bad "$c container securityContext lacks $want"
  done
  grep -Eq '^ *- ALL$' <<<"$sc" || bad "$c container securityContext does not drop ALL capabilities"
done
# The pod settings, separately.
pod=$(section "$deploy" 6 'securityContext:')
for want in 'runAsNonRoot: true' 'type: RuntimeDefault'; do
  grep -Eq "^ *${want}$" <<<"$pod" || bad "pod securityContext lacks $want"
done
has '^      automountServiceAccountToken: false$' 'automountServiceAccountToken: false'
has 'name: MATRIX_ACCESS_TOKEN$' 'secretEnv variable'
has 'name: DATABASE_URL$' 'databaseUrl becomes DATABASE_URL'
has 'secretKeyRef:' 'Secret reference'
lacks '^kind: (Ingress|PersistentVolumeClaim|Secret)$' 'Ingress, PersistentVolumeClaim or Secret'

# The pod follows the ConfigMap: a changed env changes the checksum annotation.
sum() { render --set-string "$1" | sed -n 's#^ *checksum/config: ##p'; }
a=$(sum env.A=1) b=$(sum env.A=2)
{ [ -n "$a" ] && [ "$a" != "$b" ]; } || bad "env change does not change checksum/config ($a, $b)"
[ "$(sum env.A=1)" = "$a" ] || bad "checksum/config is not stable"

# ServiceMonitor only when enabled.
lacks '^kind: ServiceMonitor$' 'ServiceMonitor by default'
sm=$(render --set metrics.serviceMonitor.enabled=true --set metrics.serviceMonitor.labels.release=prom)
grep -Eq '^kind: ServiceMonitor$' <<<"$sm" || bad "enabled ServiceMonitor not rendered"
grep -Eq 'port: metrics$' <<<"$sm" && grep -Eq 'release: prom$' <<<"$sm" || bad "ServiceMonitor port or labels"

must_fail() {
  if render "$@" >/dev/null 2>&1; then bad "expected failure: $*"; fi
}
must_fail --set unknown=1
must_fail --set replicaCount=2
must_fail --set image.pullPolicy=Sometimes

[ "$fail" = 0 ] && echo "chart ok"
exit "$fail"
