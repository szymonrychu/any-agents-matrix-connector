#!/usr/bin/env bash
# Container smoke test: `version` runs, `serve` without settings exits 78, and with settings but
# no cluster it serves /healthz (200) and /readyz (503) on the metrics port. Usage: scripts/smoke-image.sh IMAGE
set -euo pipefail

image=${1:?usage: smoke-image.sh IMAGE}
port=${PORT:-19090}
name=any-agents-matrix-connector-smoke-$$
trap 'docker logs "$name" 2>&1 | tail -n 40 || true; docker rm -f "$name" >/dev/null 2>&1 || true' EXIT

docker run --rm "$image" version | head -n 1 | grep -q '^any-agents-matrix-connector ' || { echo "version output unexpected" >&2; exit 1; }

code=0
docker run --rm "$image" serve >/dev/null 2>&1 || code=$?
[ "$code" = 78 ] || { echo "serve without settings exited $code, want 78" >&2; exit 1; }

# Example settings only. The published port is bound to the host loopback only.
docker run -d --name "$name" -p "127.0.0.1:$port:9090" \
  -e OPERATOR_URL=http://operator.example.com:8080 \
  -e NAMESPACES=sessions \
  -e TOOLS_TOKEN=smoke \
  -e FILES_URL=http://connector.example.com:8081 \
  "$image" >/dev/null

base=http://127.0.0.1:$port
for _ in $(seq 1 60); do
  curl -fsS "$base/healthz" >/dev/null 2>&1 && break
  sleep 1
done
curl -fsS "$base/healthz" >/dev/null
code=$(curl -sS -o /dev/null -w '%{http_code}' "$base/readyz")
[ "$code" = 503 ] || { echo "readyz without a cluster answered $code, want 503" >&2; exit 1; }
echo "smoke ok: $image"
