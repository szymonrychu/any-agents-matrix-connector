#!/usr/bin/env bash
# Usage: docker image ls --format '{{.Repository}}:{{.Tag}}' | scripts/assert-snapshot-images.sh VERSION
# Asserts the snapshot built without a Docker Hub namespace or floating tags (all platforms)
# produced ghcr.io/szymonrychu/any-agents-matrix-connector:VERSION-<arch> for every dockers_v2 platform and no other any-agents-matrix-connector image.
set -euo pipefail
version=${1:?usage: assert-snapshot-images.sh VERSION}
want=ghcr.io/szymonrychu/any-agents-matrix-connector
fail=0
refs=$(cat)

# dockers_v2 loads one image per platform locally, tagged VERSION-ARCH.
config=$(dirname "$0")/../.goreleaser.yaml
archs=$(sed -n 's/^ *platforms: *\[\(.*\)\].*/\1/p' "$config" | tr ',' '\n' | sed -n 's|^ *linux/\([a-z0-9]*\) *$|\1|p')
[ -n "$archs" ] || archs=$'amd64\narm64'
for arch in $archs; do
  grep -qxF "$want:$version-$arch" <<<"$refs" || {
    echo "FAIL: expected image $want:$version-$arch was not built" >&2
    fail=1
  }
done
while IFS= read -r ref; do
  [ -n "$ref" ] || continue
  repo=${ref%:*}
  tag=${ref##*:}
  case "$repo" in
    *any-agents-matrix-connector) ;;
    *) continue ;;
  esac
  [ "$repo" = "$want" ] || { echo "FAIL: image outside $want leaked: $ref" >&2; fail=1; }
  [[ "$tag" =~ ^latest(-[a-z0-9]+)?$ ]] && { echo "FAIL: floating latest tag leaked: $ref" >&2; fail=1; }
  if [[ "$tag" =~ ^[0-9]+\.[0-9]+(-[a-z0-9]+)?$ ]]; then
    echo "FAIL: floating minor tag leaked: $ref" >&2
    fail=1
  fi
done <<<"$refs"
exit "$fail"
