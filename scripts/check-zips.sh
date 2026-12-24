#!/usr/bin/env bash
# Checks the release zips in DIST (default dist): one zip per platform with the binary,
# LICENSE, README.md and third-party notices; every zip listed in checksums.txt and the
# checksums verify; the linux amd64 binary runs `any-agents-matrix-connector version`.
# Usage: scripts/check-zips.sh [DIST]
set -euo pipefail
dist=$(cd "${1:-dist}" && pwd)
cd "$dist"
fail=0
for p in linux_amd64 linux_arm64 darwin_amd64 darwin_arm64 windows_amd64 windows_arm64; do
  n=$(find . -maxdepth 1 -name "any-agents-matrix-connector_*_${p}.zip" | wc -l)
  [ "$n" -eq 1 ] || { echo "FAIL: want exactly one zip for $p, found $n" >&2; fail=1; continue; }
  z=$(basename "$(ls any-agents-matrix-connector_*_"${p}".zip)")
  bin=any-agents-matrix-connector
  case "$p" in windows_*) bin=any-agents-matrix-connector.exe ;; esac
  list=$(unzip -Z1 "$z")
  for want in "$bin" LICENSE README.md; do
    grep -qxF "$want" <<<"$list" || { echo "FAIL: $z lacks $want" >&2; fail=1; }
  done
  grep -q '^THIRD_PARTY_NOTICES/.*LICENSE' <<<"$list" || { echo "FAIL: $z lacks third-party notices" >&2; fail=1; }
  grep -qF "  $z" checksums.txt || { echo "FAIL: $z missing from checksums.txt" >&2; fail=1; }
done
[ "$fail" -eq 0 ] || exit 1
sha256sum --check --ignore-missing checksums.txt
z=$(ls any-agents-matrix-connector_*_linux_amd64.zip)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
unzip -q "$z" -d "$tmp"
out=$("$tmp/any-agents-matrix-connector" version)
echo "$out"
want=$(jq -r .version metadata.json)
head -n 1 <<<"$out" | grep -qxF "any-agents-matrix-connector $want" || { echo "FAIL: want 'any-agents-matrix-connector $want' from the version command" >&2; exit 1; }
