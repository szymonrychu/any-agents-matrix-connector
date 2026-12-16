# kagent-matrix-connector

Connects Matrix rooms to kagent agents. One Go binary, `kagent-matrix-connector`, built without CGO.

It syncs the Matrix account of a bot (bridged Messenger chats included), turns the new messages of an allowed room into a turn of the room's kagent agent, gives agents MCP tools to post, react, read the history, keep room notes, move files and ask for rooms, and has a page where the owner allows chats and decides requests. Every step is stored in Postgres, so a restart goes on without a second turn or a second post.

## Use

    kagent-matrix-connector serve     # run the service
    kagent-matrix-connector migrate   # bring the database in DATABASE_URL to the newest schema
    kagent-matrix-connector room list
    kagent-matrix-connector room import --room <id> --agent <namespace/name> < room.json
    kagent-matrix-connector room export --room <id>
    kagent-matrix-connector room take-over --room <id> --after-event <event id>
    kagent-matrix-connector config migrate [--dry-run] [--show-values] [--again]   # tables -> cluster objects
    kagent-matrix-connector config export                # all objects as YAML
    kagent-matrix-connector config export-to-database    # way back to 0.1.2
    kagent-matrix-connector room pause --room <id> [--wait] [--wait-timeout 10m] [--show-text]
    kagent-matrix-connector version

Settings are environment variables; `internal/config/config.go` lists them with their defaults and limits. A missing or wrong one ends the process with exit code 78 and a message that names the variable, never its value. A wrong command line exits 2. `docs/runbook.md` has the switch of a room from another connector, the rollback, the token rotation and the stuck outbox.

| Setting | Default | Meaning |
|---|---|---|
| `POD_NAMESPACE` | required | the namespace of the three kinds (the chart sets it from the pod) |
| `CONNECTOR_NAME` | `kagent-matrix-connector` | the one `MatrixConnector` object that counts (the release name) |
| `KUBECONFIG` | unset | for tests only; without it the pod's own token is used |

The values of the old limits and defaults (`MATRIX_DEFAULT_POLICY`, `MATRIX_RUN_TIMEOUT_SECONDS` and the rest of the list in the chart) are fields of the `MatrixConnector` object now; `serve` ignores them and logs one warning that names those still set. `serve` is not ready, and answers nothing, until it has read the objects once, and it refuses to start while the old tables hold configuration that `config migrate` has not moved. The working process writes the `status` of every object (`kubectl get mxr`) and events (`Paused`, `Resumed`, `AccessDenied`, `AgentMissing`, `TurnFailed`, `TurnTimedOut`) on changes only. `room pause` empties the queue only after `status.observedGeneration` shows that the working process has the pause (10 seconds), else it changes no message.

`serve` listens on `TOOLS_ADDR` (`:8080`, the MCP tools at `/mcp` and the file addresses), `PAGE_ADDR` (`:8081`, the page at `/matrix/`) and `METRICS_ADDR` (`:9090`, `/metrics`, `/healthz`, `/readyz`). Only one process works at a time: it holds a Postgres advisory lock, and a second one waits, alive but not ready, until the first one ends. `/readyz` is 200 while the process holds the lock and its last sync is newer than three sync timeouts (at least 30 s). The order at the start is: lock, check that the token belongs to `MATRIX_USER_ID` and `MATRIX_DEVICE_ID`, the open runs, then the sync. A refused token or a lost lock ends the process with 1; SIGTERM ends it with 0 after at most `MATRIX_SHUTDOWN_GRACE_SECONDS`. Settled rows older than `MATRIX_RETENTION_DAYS` are deleted once a day.

The API (off unless `API_CALLERS` is set; a list of ServiceAccount subjects) listens on `API_ADDR` (`:8082`). Settings: `API_AUDIENCE` (`kagent-matrix-connector-api`), `API_CALLER_ISSUER` and `API_JWKS_URL` (the cluster, in-cluster defaults), `API_JWKS_CA_FILE`, `API_JWKS_TOKEN_FILE`, `API_PERSON_CLIENTS` (required: the Keycloak `azp` values of people), `PAGE_OIDC_ISSUER` and `PAGE_OIDC_GROUP` (as the page), `API_ALERT_LINK_PREFIX` (required: alert links must start with it), `API_ALERTS_PER_HOUR` (30).

Metrics (besides the Go and process ones): `kmc_sync_last_success_timestamp_seconds`, `kmc_sync_skipped_total`, `kmc_outbound_oldest_pending_seconds`, `kmc_outbound_unclear_total`, `kmc_run_oldest_starting_seconds`, `kmc_foreign_posts_total`, `kmc_turns_total{result}`, `kmc_turn_duration_seconds`, `kmc_inbound_total{status,reason}`, `kmc_sends_total{result}`, `kmc_config_age_seconds` (time since the snapshot was last seen to equal the objects; grows while the watch is stuck or the API server is away).

## Install

Image: `ghcr.io/szymonrychu/kagent-matrix-connector:<version>`.
Charts, both with the same version: `oci://ghcr.io/szymonrychu/charts/kagent-matrix-connector-crds` (the three CRDs, installed first, kept when the release is removed) and `oci://ghcr.io/szymonrychu/charts/kagent-matrix-connector`.

    helm install kagent-matrix-connector-crds oci://ghcr.io/szymonrychu/charts/kagent-matrix-connector-crds --version 0.2.0
    helm install connector oci://ghcr.io/szymonrychu/charts/kagent-matrix-connector --version 0.2.0 -f values.yaml

with the required values (the chart refuses to render without them, and refuses settings it does not know):

    databaseUrl: {secretName: connector-db, key: uri}
    secretEnv:
      MATRIX_ACCESS_TOKEN: {secretName: matrix, key: token}
    env:
      MATRIX_HOMESERVER_URL: https://matrix.example.com
      MATRIX_USER_ID: "@bot:example.com"
      KAGENT_URL: http://kagent.example.com:8083
      KAGENT_OWNER_ISSUER: https://sso.example.com/realms/example
      KAGENT_OWNER_SUBJECT: owner-subject
      TOOLS_PUBLIC_URL: http://connector.example.com:8080
      PAGE_PUBLIC_URL: https://kagent.example.com/matrix/
      PAGE_OIDC_ISSUER: https://sso.example.com/realms/example

The pod listens on 8080 (tools and files), 8081 (page) and 9090 (health and metrics), and on 8082 (JSON API) with `api.enabled: true`. It runs as one replica with the `Recreate` strategy, as its own ServiceAccount, with a projected token (one hour, renewed by the kubelet) for this pod only.

**Configuration objects.** `connector.spec` is the `MatrixConnector` object, named like the release, always rendered (an empty spec gives `spec: {}`) and copied as given: the chart adds no default, because every field helm writes belongs to git and cannot be changed on the page. The settings that moved there (`MATRIX_DEFAULT_POLICY`, `MATRIX_GROUP_TRIGGER`, `MATRIX_OWNER_ROOM`, the turn, agent, media, notes and history limits) are refused under `env`, with the name of the new field. See `docs/runbook.md` for the install order, the dry run, the move and the way back.

**Rights.** One Role in the release's namespace: `get, list, watch, create, update, patch, delete` on `matrixconnectors`, `matrixrooms` and `matrixaccessrules`; `get, update, patch` on their `status`; `create, patch` on `events` of the group `events.k8s.io`. No Secrets, no ClusterRole.

**JSON API** (`api.enabled`): needs `env.API_CALLERS` (ServiceAccount subjects), `env.API_ALERT_LINK_PREFIX` and `env.API_PERSON_CLIENTS`; `env.API_ALERTS_PER_HOUR` is optional; `API_ADDR` is fixed to `:8082`. The Service gets the port `api` only then.

**Network policies** (`networkPolicy.enabled`, off by default; Cilium). With them on, the pod can reach the API server (`toEntities: kube-apiserver`) and nothing else, because a policy that selects a pod makes deny the default of its direction. The chart therefore refuses to render until you list everything else in `networkPolicy.egress.extra` (database, Matrix homeserver, kagent, OIDC issuers, DNS) and `networkPolicy.ingress.extra` (callers of 8080, the gateway to 8081, metrics on 9090). Port 8082 is open only to the pods that match `networkPolicy.ingress.api`:

    networkPolicy:
      enabled: true
      egress:
        extra:
          - toEndpoints:
              - matchLabels: {"k8s:io.kubernetes.pod.namespace": kube-system, "k8s:k8s-app": kube-dns}
            toPorts: [{ports: [{port: "53", protocol: ANY}], rules: {dns: [{matchPattern: "*"}]}}]
          - toFQDNs: [{matchName: matrix.example.com}]
            toPorts: [{ports: [{port: "443", protocol: TCP}]}]
          - toEndpoints:
              - matchLabels: {"k8s:io.kubernetes.pod.namespace": databases}
            toPorts: [{ports: [{port: "5432", protocol: TCP}]}]
      ingress:
        api: {namespace: console, podLabels: {app.kubernetes.io/name: any-agents}}
        extra:
          - fromEntities: [cluster]

## Develop

Tools come from mise: `mise install`. The tests need a real Postgres, which mise 2026.12.8 or newer downloads prebuilt (older mise compiles it from source and needs a C compiler, readline, zlib, ICU, OpenSSL, bison, flex and pkg-config).

    mise run lint
    mise run test
    mise run test:race
    mise run test:critical
    mise run check:chart      # both charts, the refusals, release.yml; helm only
    mise run check:hygiene
    mise run licenses
    mise run release:snapshot   # needs Docker

## License

Apache-2.0, see `LICENSE`.
