#!/usr/bin/env bash
# Container smoke test: `version` runs, `serve` without settings exits 78, and with settings but
# no reachable database it serves /healthz (200) and /readyz (503) on the metrics port while it
# waits for the database. Usage: scripts/smoke-image.sh IMAGE
set -euo pipefail

image=${1:?usage: smoke-image.sh IMAGE}
port=${PORT:-19090}
name=any-agents-matrix-connector-smoke-$$
trap 'docker logs "$name" 2>&1 | tail -n 40 || true; docker rm -f "$name" >/dev/null 2>&1 || true' EXIT

docker run --rm "$image" version | head -n 1 | grep -q '^any-agents-matrix-connector ' || { echo "version output unexpected" >&2; exit 1; }

code=0
docker run --rm "$image" serve >/dev/null 2>&1 || code=$?
[ "$code" = 78 ] || { echo "serve without settings exited $code, want 78" >&2; exit 1; }

# Example settings only; nothing listens at the database address, so the service stays not ready.
# The published port is bound to the host loopback only.
docker run -d --name "$name" -p "127.0.0.1:$port:9090" \
  -e DATABASE_URL=postgres://smoke@127.0.0.1:1/smoke \
  -e MATRIX_HOMESERVER_URL=https://matrix.example.com \
  -e MATRIX_USER_ID=@bot:example.com \
  -e MATRIX_ACCESS_TOKEN=smoke \
  -e POD_NAMESPACE=smoke \
  -e CONNECTOR_NAME=smoke \
  -e KAGENT_URL=http://kagent.example.com \
  -e KAGENT_OWNER_ISSUER=https://sso.example.com/realms/example \
  -e KAGENT_OWNER_SUBJECT=owner \
  -e TOOLS_PUBLIC_URL=http://connector.example.com:8080 \
  -e PAGE_PUBLIC_URL=https://kagent.example.com/matrix/ \
  -e PAGE_OIDC_ISSUER=https://sso.example.com/realms/example \
  "$image" >/dev/null

base=http://127.0.0.1:$port
for _ in $(seq 1 60); do
  curl -fsS "$base/healthz" >/dev/null 2>&1 && break
  sleep 1
done
curl -fsS "$base/healthz" >/dev/null
ready=$(curl -sS -o /dev/null -w '%{http_code}' "$base/readyz")
[ "$ready" = 503 ] || { echo "readyz = $ready without a database, want 503" >&2; exit 1; }
echo "smoke ok: $image"
