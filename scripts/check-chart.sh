#!/usr/bin/env bash
# Chart check: exactly two charts (the connector and its CRDs); lint and template pass; the rendered Deployment is
# a hardened single replica with the three ports, probes on the metrics port and a config checksum; no Secret,
# Ingress or PersistentVolumeClaim; unknown values and settings, the fixed addresses and missing required settings
# fail. Rights: one Role (three kinds, their status, events) and a RoleBinding, no ClusterRole, own ServiceAccount
# with a projected token. connector.spec is the MatrixConnector object, as given. Init containers migrate and
# config migrate. The settings that moved to connector.spec are refused with the new field. api.enabled opens 8082.
# Network policies are off and, when on, need the lists that keep everything else alive. release.yml publishes both
# charts with one version. The CRD chart is linted and rendered: three kept CustomResourceDefinitions, nothing else.
# Needs helm only (no cluster). The server-side apply and the rights run against envtest in internal/chartrbac.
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
[ "$n" = 2 ] || { echo "want exactly two charts, found $n" >&2; exit 1; }

# The required values: the Secrets and the plain settings the service cannot start without.
required=(
  --set secretEnv.MATRIX_ACCESS_TOKEN.secretName=matrix --set secretEnv.MATRIX_ACCESS_TOKEN.key=token
  --set databaseUrl.secretName=db --set databaseUrl.key=url
  --set env.MATRIX_HOMESERVER_URL=https://matrix.example.com --set env.MATRIX_USER_ID=@bot:example.com
  --set env.KAGENT_URL=http://kagent.example.com --set env.KAGENT_OWNER_ISSUER=https://sso.example.com/realms/example
  --set env.KAGENT_OWNER_SUBJECT=owner --set env.TOOLS_PUBLIC_URL=http://connector.example.com:8080
  --set env.PAGE_PUBLIC_URL=https://kagent.example.com/matrix/ --set env.PAGE_OIDC_ISSUER=https://sso.example.com/realms/example
)
render() { helm template rel "$chart" "${required[@]}" "$@"; }

helm lint --strict "$chart" "${required[@]}"
out=$(render)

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
svc=$(render -s templates/service.yaml)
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
deploy=$(render -s templates/deployment.yaml)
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
a=$(sum env.MATRIX_LOG_LEVEL=INFO) b=$(sum env.MATRIX_LOG_LEVEL=DEBUG)
{ [ -n "$a" ] && [ "$a" != "$b" ]; } || bad "env change does not change checksum/config ($a, $b)"
[ "$(sum env.MATRIX_LOG_LEVEL=INFO)" = "$a" ] || bad "checksum/config is not stable"

# The pod gets time to stop: terminationGracePeriodSeconds comes from a value (default 30), and a
# MATRIX_SHUTDOWN_GRACE_SECONDS (default 20) that is not below it is refused.
has '^      terminationGracePeriodSeconds: 30$' 'terminationGracePeriodSeconds: 30 by default'
grep -Eq '^      terminationGracePeriodSeconds: 90$' <<<"$(render --set terminationGracePeriodSeconds=90 --set-string env.MATRIX_SHUTDOWN_GRACE_SECONDS=60)" ||
  bad "terminationGracePeriodSeconds does not follow its value"

# ServiceMonitor only when enabled.
lacks '^kind: ServiceMonitor$' 'ServiceMonitor by default'
sm=$(render --set metrics.serviceMonitor.enabled=true --set metrics.serviceMonitor.labels.release=prom)
grep -Eq '^kind: ServiceMonitor$' <<<"$sm" || bad "enabled ServiceMonitor not rendered"
grep -Eq 'port: metrics$' <<<"$sm" && grep -Eq 'release: prom$' <<<"$sm" || bad "ServiceMonitor port or labels"

must_fail() {
  if render "$@" >/dev/null 2>&1; then bad "expected failure: $*"; fi
}
# A missing required value fails, without any of the required ones too.
if helm template rel "$chart" >/dev/null 2>&1; then bad "expected failure without the required values"; fi
for v in databaseUrl.secretName secretEnv.MATRIX_ACCESS_TOKEN env.MATRIX_HOMESERVER_URL env.MATRIX_USER_ID env.KAGENT_URL \
  env.KAGENT_OWNER_ISSUER env.KAGENT_OWNER_SUBJECT env.TOOLS_PUBLIC_URL env.PAGE_PUBLIC_URL env.PAGE_OIDC_ISSUER; do
  must_fail --set "$v=null"
done
# Unknown settings, the fixed addresses and other secrets fail.
must_fail --set env.MATRIX_HOMESERVER=https://matrix.example.com
must_fail --set env.TOOLS_ADDR=:9999
must_fail --set env.PAGE_ADDR=:9999
must_fail --set env.METRICS_ADDR=:9999
must_fail --set env.DATABASE_URL=x
must_fail --set env.MATRIX_ACCESS_TOKEN=x
must_fail --set secretEnv.OTHER.secretName=s --set secretEnv.OTHER.key=k
must_fail --set unknown=1
must_fail --set replicaCount=2
must_fail --set image.pullPolicy=Sometimes
must_fail --set-string env.MATRIX_SHUTDOWN_GRACE_SECONDS=30
must_fail --set-string env.MATRIX_SHUTDOWN_GRACE_SECONDS=45 --set terminationGracePeriodSeconds=40
must_fail --set terminationGracePeriodSeconds=20
must_fail --set terminationGracePeriodSeconds=0

# Rights: one Role in the namespace of the release, three kinds, their status and events, nothing else.
role=$(render -s templates/role.yaml)
[ "$(grep -Ec '^kind: Role$' <<<"$role")" = 1 ] || bad "want exactly one Role"
[ "$(grep -Ec '^kind: RoleBinding$' <<<"$role")" = 1 ] || bad "want exactly one RoleBinding"
lacks '^kind: (ClusterRole|ClusterRoleBinding)$' 'ClusterRole or ClusterRoleBinding'
rules=$(sed -n '/^rules:$/,/^---$/p' <<<"$role" | grep -v '^---$')
want_rules='  - apiGroups: [matrix.szymonrychu.github.io]
    resources: [matrixconnectors, matrixrooms, matrixaccessrules]
    verbs: [get, list, watch, create, update, patch, delete]
  - apiGroups: [matrix.szymonrychu.github.io]
    resources: [matrixconnectors/status, matrixrooms/status, matrixaccessrules/status]
    verbs: [get, update, patch]
  - apiGroups: [events.k8s.io]
    resources: [events]
    verbs: [create, patch]'
[ "$(grep -v '^ *#' <<<"$rules" | tail -n +2)" = "$want_rules" ] || bad "the Role holds other rules than the three kinds, their status and events"
! grep -Eq 'secrets|"\*"|\*' <<<"$(grep -v '^ *#' <<<"$rules")" || bad "the Role must not name Secrets or a wildcard"
grep -Eq '^    namespace: example$' <<<"$(render -n example -s templates/role.yaml)" || bad "the RoleBinding subject must carry the release namespace"
# The pod runs as its own ServiceAccount with a projected token that has a limited life; the default token is not mounted.
sa="rel-kagent-matrix-connector"
has "^      serviceAccountName: $sa\$" 'the pod runs as the chart ServiceAccount'
grep -Eq "^  name: $sa\$" <<<"$(render -s templates/serviceaccount.yaml)" || bad "ServiceAccount name"
grep -Eq '^automountServiceAccountToken: false$' <<<"$(render -s templates/serviceaccount.yaml)" || bad "the ServiceAccount must not automount its token"
has '^ *expirationSeconds: 3600$' 'projected token with a limited life'
has '^ *name: kube-root-ca.crt$' 'projected CA'
lacks '^ *tokenRequest' 'tokenRequest'
# Both init containers and the service know their object and namespace and mount the token (the first one needs no API server).
vol=$(section "$deploy" 6 'volumes:')
grep -Eq '^ *- name: kube-api-access$' <<<"$vol" || bad "volume kube-api-access"
for c in main cm; do
  blk=$main
  [ "$c" = cm ] && blk=$(section "$deploy" 8 '- name: config-migrate')
  [ -n "$blk" ] || bad "container $c not found"
  grep -Eq '^ *- name: CONNECTOR_NAME$' <<<"$blk" && grep -Eq '^ *value: "rel"$' <<<"$blk" || bad "$c: CONNECTOR_NAME must be the release name"
  grep -Eq '^ *fieldPath: metadata.namespace$' <<<"$blk" || bad "$c: POD_NAMESPACE from the downward API"
  grep -Eq '^ *mountPath: /var/run/secrets/kubernetes.io/serviceaccount$' <<<"$blk" || bad "$c: mounts the projected token"
done
# Init containers: migrate, then config migrate with the same settings, image and hardening.
cm=$(section "$deploy" 8 '- name: config-migrate')
grep -Eq '^ *args: \[config, migrate\]$' <<<"$cm" || bad "init container config-migrate runs config migrate"
order=$(grep -E '^        - name: (migrate|config-migrate)$' <<<"$deploy" | tr -d ' \n')
[ "$order" = "-name:migrate-name:config-migrate" ] || bad "init order must be migrate, then config-migrate ($order)"
[ "$(grep -E '^ *image: ' <<<"$cm")" = "$(grep -E '^ *image: ' <<<"$init")" ] || bad "init containers use different images"
grep -Eq '^ *- name: DATABASE_URL$' <<<"$cm" || bad "config-migrate needs the DATABASE_URL"
sc=$(section "$cm" 10 'securityContext:')
for want in 'runAsNonRoot: true' 'readOnlyRootFilesystem: true' 'allowPrivilegeEscalation: false' 'type: RuntimeDefault'; do
  grep -Eq "^ *${want}$" <<<"$sc" || bad "config-migrate securityContext lacks $want"
done

# connector.spec becomes the MatrixConnector object, named like the release, always rendered.
mc=$(render -s templates/matrixconnector.yaml)
grep -Eq '^kind: MatrixConnector$' <<<"$mc" && grep -Eq '^apiVersion: matrix.szymonrychu.github.io/v1alpha1$' <<<"$mc" || bad "MatrixConnector not rendered by default"
grep -Eq '^  name: rel$' <<<"$mc" || bad "the MatrixConnector must carry the name of the release"
[ "$(sed -n '/^spec:/,$p' <<<"$mc")" = "spec: {}" ] || bad "an empty connector.spec must render as spec: {} with no default added"
# The fields come out as they went in: nothing added, nothing changed, large numbers whole.
specvals=$(mktemp)
cat >"$specvals" <<'YAML'
connector:
  spec:
    groupTrigger: All
    turns:
      runTimeout: 4h
    agentLimits:
      roomFileBytesPerHour: 209715200
    agents:
      - namespace: kagent
        name: assistant
        mayRequestRooms: true
YAML
got=$(render -f "$specvals" -s templates/matrixconnector.yaml | sed -n '/^spec:/,$p')
rm -f "$specvals"
want='spec:
  agentLimits:
    roomFileBytesPerHour: 209715200
  agents:
  - mayRequestRooms: true
    name: assistant
    namespace: kagent
  groupTrigger: All
  turns:
    runTimeout: 4h'
[ "$got" = "$want" ] || bad "connector.spec is not rendered exactly as given: $got"
must_fail --set connector.spec.unknownField=1
must_fail --set connector.other=1

# The settings that moved to connector.spec are refused, and the message names the new field. The table is the
# list of plan.md ("Settings from the environment") with the fields of crd-contract.md.
moved='
MATRIX_DEFAULT_POLICY=defaultPolicy
MATRIX_GROUP_TRIGGER=groupTrigger
MATRIX_OWNER_ROOM=ownerRoomID
MATRIX_RUN_TIMEOUT_SECONDS=turns.runTimeout
MATRIX_MAX_NEW_SESSIONS=turns.maxNewSessions
MATRIX_MAX_QUEUED_PER_ROOM=turns.maxQueuedPerRoom
MATRIX_MAX_INBOUND_CHARS=turns.maxInboundChars
MATRIX_REPLY_CHUNK_CHARS=turns.replyChunkChars
MATRIX_MEDIA_MENTION_WINDOW_SECONDS=turns.mediaMentionWindow
MATRIX_ROOM_MEMORY_RULE=turns.memoryRule
MATRIX_AGENT_RATE_PER_MINUTE=agentLimits.sendsPerMinute
MATRIX_AGENT_ROOM_CHUNKS_PER_HOUR=agentLimits.roomChunksPerHour
MATRIX_ROOM_REQUESTS_PER_HOUR=agentLimits.roomRequestsPerHour
MATRIX_AGENT_ATTACHMENT_REQUESTS_PER_10MIN=agentLimits.attachmentRequestsPer10Minutes
MATRIX_AGENT_FILES_PER_SEND=agentLimits.filesPerSend
MATRIX_AGENT_IMAGE_MAX_BYTES=agentLimits.imageMaxBytes
MATRIX_AGENT_FILE_MAX_BYTES=agentLimits.fileMaxBytes
MATRIX_AGENT_ROOM_FILE_BYTES_PER_HOUR=agentLimits.roomFileBytesPerHour
MATRIX_INBOUND_MEDIA_MAX_BYTES=inboundMedia.maxBytes
MATRIX_INBOUND_ATTACH_MAX_BYTES=inboundMedia.attachMaxBytes
MATRIX_INBOUND_IMAGE_MAX_EDGE=inboundMedia.imageMaxEdge
MATRIX_INBOUND_IMAGE_MAX_PIXELS=inboundMedia.imageMaxPixels
MATRIX_ROOM_NOTES_MAX_CHARS=notes.maxChars
MATRIX_ROOM_NOTES_SECTION_MAX_CHARS=notes.sectionMaxChars
MATRIX_HISTORY_CRAWL_MAX_EVENTS=history.crawlMaxEvents
MATRIX_RETENTION_DAYS=history.retentionDays
'
for pair in $moved; do
  var=${pair%%=*} field=${pair#*=}
  msg=$(render --set-string "env.$var=1" 2>&1 >/dev/null) && { bad "env.$var is accepted but moved to connector.spec.$field"; continue; }
  grep -Fq "env.$var was removed: set connector.spec.$field " <<<"$msg" || bad "env.$var is refused without naming connector.spec.$field: $msg"
done
# The JSON API: off by default; with api.enabled its port and Service port appear, API_ADDR is fixed by the chart.
lacks 'containerPort: 8082$' 'API port without api.enabled'
lacks 'API_ADDR' 'API_ADDR without api.enabled'
api=(--set api.enabled=true --set-string env.API_CALLERS=system:serviceaccount:console:console --set-string env.API_ALERT_LINK_PREFIX=https://agents.example.com/ --set-string env.API_PERSON_CLIENTS=console)
apiout=$(render "${api[@]}")
grep -Eq '^ *- name: api$' <<<"$apiout" && grep -Eq 'containerPort: 8082$' <<<"$apiout" || bad "api.enabled does not open port 8082"
grep -Eq '^ *port: 8082$' <<<"$(render "${api[@]}" -s templates/service.yaml)" || bad "api.enabled does not add the Service port 8082"
grep -Fq 'API_ADDR: ":8082"' <<<"$apiout" || bad "api.enabled must fix API_ADDR to :8082"
must_fail --set api.enabled=true
must_fail --set api.enabled=true --set-string env.API_CALLERS=system:serviceaccount:console:console --set-string env.API_ALERT_LINK_PREFIX=https://agents.example.com/
must_fail --set api.enabled=true --set-string env.API_CALLERS=system:serviceaccount:console:console --set-string env.API_PERSON_CLIENTS=console
must_fail --set-string env.API_CALLERS=system:serviceaccount:console:console --set-string env.API_ALERT_LINK_PREFIX=https://agents.example.com/
must_fail --set api.enabled=true --set-string env.API_ADDR=:9999 "${api[@]:2}"
must_fail --set api.enabled=maybe

# Network policies: off by default; on, the API server is allowed, 8082 only for the given namespace and pod labels,
# and the lists that keep everything else alive (database, homeserver, kagent, DNS, callers) are required.
lacks '^kind: (CiliumNetworkPolicy|NetworkPolicy)$' 'a network policy by default'
np_values=$(mktemp)
cat >"$np_values" <<'YAML'
networkPolicy:
  enabled: true
  egress:
    extra:
      - toFQDNs: [{matchName: matrix.example.com}]
        toPorts: [{ports: [{port: "443", protocol: TCP}]}]
  ingress:
    api: {namespace: console, podLabels: {app.kubernetes.io/name: any-agents}}
    extra:
      - fromEntities: [cluster]
YAML
np=$(render -f "$np_values" "${api[@]}" -s templates/networkpolicy.yaml)
[ "$(grep -Ec '^kind: CiliumNetworkPolicy$' <<<"$np")" = 2 ] || bad "network policies: want an egress and an ingress CiliumNetworkPolicy"
grep -Eq '^ *- kube-apiserver$' <<<"$np" || bad "network policy: egress to the API server (toEntities kube-apiserver)"
grep -Eq '^ *- matchName: matrix.example.com$' <<<"$np" || bad "network policy: egress.extra is not rendered"
grep -Eq '^ *- fromEntities:$' <<<"$np" || bad "network policy: ingress.extra is not rendered"
grep -Eq '^ *"k8s:io.kubernetes.pod.namespace": "console"$' <<<"$np" && grep -Eq '^ *"app.kubernetes.io/name": "any-agents"$' <<<"$np" &&
  grep -Eq '^ *- port: "8082"$' <<<"$np" || bad "network policy: port 8082 only from the given namespace and pod labels"
grep -Eq '^ *- port: "8082"$' <<<"$(render -f "$np_values" -s templates/networkpolicy.yaml)" && bad "network policy: port 8082 is open without api.enabled"
must_fail --set networkPolicy.enabled=true
must_fail --set networkPolicy.enabled=true --set 'networkPolicy.egress.extra[0].toEntities[0]=world'
must_fail -f "$np_values" --set networkPolicy.ingress.api.namespace= "${api[@]}"
must_fail -f "$np_values" --set networkPolicy.ingress.api.podLabels=null "${api[@]}"
must_fail -f "$np_values" --set networkPolicy.egress.extra=null
must_fail -f "$np_values" --set networkPolicy.ingress.extra=null
must_fail --set networkPolicy.unknown=1
rm -f "$np_values"

# The CRD chart: lint and template; three CustomResourceDefinitions that Helm keeps on uninstall.
crds=charts/kagent-matrix-connector-crds
helm lint --strict "$crds"
crdout=$(helm template rel "$crds")
[ "$(grep -Ec '^kind: CustomResourceDefinition$' <<<"$crdout")" = 3 ] || bad "crds: want exactly three CustomResourceDefinitions"
[ "$(grep -Ec '^    helm.sh/resource-policy: keep$' <<<"$crdout")" = 3 ] || bad "crds: every CRD must carry helm.sh/resource-policy: keep"
[ "$(grep -Ec '^kind: ' <<<"$crdout")" = 3 ] || bad "crds: only CustomResourceDefinitions may be rendered"

# release.yml publishes both charts with the same version, and both package with it.
rel=.github/workflows/release.yml
grep -Eq '^ *for chart in kagent-matrix-connector-crds kagent-matrix-connector; do$' "$rel" || bad "release.yml must publish both charts in one loop"
[ "$(grep -Ec 'helm package ' "$rel")" = 1 ] && [ "$(grep -Ec 'helm push ' "$rel")" = 1 ] || bad "release.yml must package and push every chart with the same commands (one version)"
grep -Fq -- '--version "$version" --app-version "$version"' "$rel" || bad "release.yml must give each chart the release version as version and appVersion"
pkg=$(mktemp -d)
for c in kagent-matrix-connector-crds kagent-matrix-connector; do
  helm package "charts/$c" --version 9.8.7 --app-version 9.8.7 --destination "$pkg" >/dev/null
  [ -f "$pkg/$c-9.8.7.tgz" ] || bad "helm package of $c does not give $c-9.8.7.tgz"
done
rm -rf "$pkg"

[ "$fail" = 0 ] && echo "chart ok"
exit "$fail"
