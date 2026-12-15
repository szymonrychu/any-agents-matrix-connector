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
    kagent-matrix-connector room pause --room <id> [--wait] [--wait-timeout 10m] [--show-text]
    kagent-matrix-connector version

Settings are environment variables; `internal/config/config.go` lists them with their defaults and limits. A missing or wrong one ends the process with exit code 78 and a message that names the variable, never its value. A wrong command line exits 2. `docs/runbook.md` has the switch of a room from another connector, the rollback, the token rotation and the stuck outbox.

`serve` listens on `TOOLS_ADDR` (`:8080`, the MCP tools at `/mcp` and the file addresses), `PAGE_ADDR` (`:8081`, the page at `/matrix/`) and `METRICS_ADDR` (`:9090`, `/metrics`, `/healthz`, `/readyz`). Only one process works at a time: it holds a Postgres advisory lock, and a second one waits, alive but not ready, until the first one ends. `/readyz` is 200 while the process holds the lock and its last sync is newer than three sync timeouts (at least 30 s). The order at the start is: lock, check that the token belongs to `MATRIX_USER_ID` and `MATRIX_DEVICE_ID`, the open runs, then the sync. A refused token or a lost lock ends the process with 1; SIGTERM ends it with 0 after at most `MATRIX_SHUTDOWN_GRACE_SECONDS`. Settled rows older than `MATRIX_RETENTION_DAYS` are deleted once a day.

Metrics (besides the Go and process ones): `kmc_sync_last_success_timestamp_seconds`, `kmc_sync_skipped_total`, `kmc_outbound_oldest_pending_seconds`, `kmc_outbound_unclear_total`, `kmc_run_oldest_starting_seconds`, `kmc_foreign_posts_total`, `kmc_turns_total{result}`, `kmc_turn_duration_seconds`, `kmc_inbound_total{status,reason}`, `kmc_sends_total{result}`.

## Install

Image: `ghcr.io/szymonrychu/kagent-matrix-connector:<version>`.
Chart: `oci://ghcr.io/szymonrychu/charts/kagent-matrix-connector`.

    helm install connector oci://ghcr.io/szymonrychu/charts/kagent-matrix-connector --version 0.1.2 -f values.yaml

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

The pod listens on 8080 (tools and files), 8081 (page) and 9090 (health and metrics). It runs as one replica with the `Recreate` strategy.

## Develop

Tools come from mise: `mise install`. The tests need a real Postgres, which mise 2026.12.8 or newer downloads prebuilt (older mise compiles it from source and needs a C compiler, readline, zlib, ICU, OpenSSL, bison, flex and pkg-config).

    mise run lint
    mise run test
    mise run test:race
    mise run test:critical
    mise run check:chart
    mise run check:hygiene
    mise run licenses
    mise run release:snapshot   # needs Docker

## License

Apache-2.0, see `LICENSE`.
