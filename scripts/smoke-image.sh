#!/usr/bin/env bash
# Container smoke test: run the image, check /healthz and /readyz on the metrics
# port and that `version` runs. Usage: scripts/smoke-image.sh IMAGE
set -euo pipefail

image=${1:?usage: smoke-image.sh IMAGE}
port=${PORT:-19090}
name=kagent-matrix-connector-smoke-$$
trap 'docker logs "$name" 2>&1 | tail -n 40 || true; docker rm -f "$name" >/dev/null 2>&1 || true' EXIT

docker run --rm "$image" version | head -n 1 | grep -q '^kagent-matrix-connector ' || { echo "version output unexpected" >&2; exit 1; }

# The published port is bound to the host loopback only.
docker run -d --name "$name" -p "127.0.0.1:$port:9090" "$image" >/dev/null

base=http://127.0.0.1:$port
for _ in $(seq 1 60); do
  curl -fsS "$base/readyz" >/dev/null 2>&1 && break
  sleep 1
done
curl -fsS "$base/readyz" >/dev/null
curl -fsS "$base/healthz" >/dev/null
echo "smoke ok: $image"
