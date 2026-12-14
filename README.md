# kagent-matrix-connector

Connects Matrix rooms to kagent agents. One Go binary, `kagent-matrix-connector`, built without CGO.

Status: skeleton. The service starts, serves `/healthz` and `/readyz` on `METRICS_ADDR` (default `:9090`) and has a chart and a release pipeline. The Matrix and kagent behaviour follows in later changes.

## Use

    kagent-matrix-connector serve     # run the service
    kagent-matrix-connector migrate   # bring the database in DATABASE_URL to the newest schema
    kagent-matrix-connector version

Settings are environment variables; `internal/config/config.go` lists them with their defaults and limits. A missing or wrong one ends the process with exit code 78 and a message that names the variable, never its value.

## Install

Image: `ghcr.io/szymonrychu/kagent-matrix-connector:<version>`.
Chart: `oci://ghcr.io/szymonrychu/charts/kagent-matrix-connector`.

    helm install connector oci://ghcr.io/szymonrychu/charts/kagent-matrix-connector --version 0.0.1 \
      --set env.MATRIX_HOMESERVER_URL=https://matrix.example.com \
      --set secretEnv.MATRIX_ACCESS_TOKEN.secretName=matrix \
      --set secretEnv.MATRIX_ACCESS_TOKEN.key=token \
      --set databaseUrl.secretName=connector-db

The pod listens on 8080 (tools and files), 8081 (page) and 9090 (health and metrics). It runs as one replica with the `Recreate` strategy.

## Develop

Tools come from mise: `mise install`. The tests need a real Postgres, which mise 2026.12.8 or newer downloads prebuilt (older mise compiles it from source and needs a C compiler, readline, zlib, ICU, OpenSSL, bison, flex and pkg-config).

    mise run lint
    mise run test
    mise run test:race
    mise run check:chart
    mise run check:hygiene
    mise run licenses
    mise run release:snapshot   # needs Docker

## License

Apache-2.0, see `LICENSE`.
