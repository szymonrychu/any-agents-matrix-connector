#!/usr/bin/env bash
# Generates THIRD_PARTY_NOTICES/ for the release zips: the license text of every
# Go module linked into the binary (go-licenses). Usage: scripts/gen-notices.sh [OUTDIR]
set -euo pipefail
cd "$(dirname "$0")/.."
export GOFLAGS=-tags=nodynamic
out=${1:-THIRD_PARTY_NOTICES}
rm -rf "$out"
# goreleaser builds linux only. segmentio/asm is MIT-0, which go-licenses does not classify: its
# text is copied below.
GOOS=linux go-licenses save ./cmd/... --save_path="$out" --ignore github.com/segmentio/asm
asm=$(go list -m -f '{{.Dir}}' github.com/segmentio/asm)
mkdir -p "$out/github.com/segmentio/asm"
cp "$asm/LICENSE" "$out/github.com/segmentio/asm/LICENSE"
test -n "$(find "$out" -type f -name 'LICENSE*' | head -n 1)" || { echo "no Go module licenses generated" >&2; exit 1; }
printf 'Third-party notices for any-agents-matrix-connector.\n\nEach directory holds the license texts of a Go module linked into the binary.\n' >"$out/README.txt"
