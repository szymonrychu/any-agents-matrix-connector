#!/usr/bin/env bash
# Generates THIRD_PARTY_NOTICES/ for the release zips: the license text of every
# Go module linked into the binary (go-licenses). Usage: scripts/gen-notices.sh [OUTDIR]
set -euo pipefail
cd "$(dirname "$0")/.."
export GOFLAGS=-tags=nodynamic
out=${1:-THIRD_PARTY_NOTICES}
rm -rf "$out"
# Dependencies differ per platform, so collect every GOOS goreleaser builds and merge
# them; go-licenses save needs a fresh dir per run.
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$out"
for goos in linux darwin windows; do
  # segmentio/asm is MIT-0, which go-licenses does not classify: its text is copied below.
  GOOS=$goos go-licenses save ./cmd/... --save_path="$tmp/$goos" --ignore github.com/segmentio/asm
  (cd "$tmp/$goos" && find . -type f) | while read -r f; do [ -e "$out/$f" ] || { mkdir -p "$out/$(dirname "$f")" && cp "$tmp/$goos/$f" "$out/$f"; }; done
done
asm=$(go list -m -f '{{.Dir}}' github.com/segmentio/asm)
mkdir -p "$out/github.com/segmentio/asm"
cp "$asm/LICENSE" "$out/github.com/segmentio/asm/LICENSE"
test -n "$(find "$out" -type f -name 'LICENSE*' | head -n 1)" || { echo "no Go module licenses generated" >&2; exit 1; }
printf 'Third-party notices for any-agents-matrix-connector.\n\nEach directory holds the license texts of a Go module linked into the binary.\n' >"$out/README.txt"
