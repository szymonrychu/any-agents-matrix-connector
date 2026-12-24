#!/usr/bin/env bash
# Project hygiene gate: no URL host outside example domains, loopback and a short
# list of public sites; no real host name of the owner anywhere; no module of the
# owner besides this one; project files and mise tasks exist; every action is
# pinned by SHA. Usage: scripts/check-hygiene.sh (from anywhere inside the repo)
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"
fail=0
bad() { echo "hygiene: $*" >&2; fail=1; }

# Hosts in tracked text files. github.com and the registries are limited to the
# owner paths this project uses; Go module paths in .go, go.mod and go.sum are
# covered by `go list -m all` below and the licenses job.
public='www.apache.org|json-schema.org|matrix.to|pkg\.go\.dev|git\.k8s\.io|([A-Za-z0-9-]+\.)+matrix\.svc\.cluster\.local'
allowed_paths='github\.com/(szymonrychu/(any-agents-matrix-connector|any-agents-session-operator|any-sdd|any-rag)|gitleaks/gitleaks|google/go-licenses)|github\.com/segmentio/asm$|ghcr\.io/szymonrychu/(any-agents-matrix-connector|any-agents-session-operator|any-sdd|any-rag|charts)|docker\.io/example/|gcr\.io/distroless/'
scan() { git ls-files -z -- . ':!*_test.go' "$@" | xargs -0 grep -IhoE "$pat" | sort -u; }
host_of() { sed -E 's#^https?://##; s#[/?\#].*##; s#.*@##; s#[^A-Za-z0-9.-].*##'; }
pat='https?://[^][[:space:]"'"'"'<>()`]+'
for h in $(scan | host_of | sort -u); do
  case $h in
    localhost | 127.0.0.1 | 0.0.0.0 | example.com | *.example.com | *.invalid | github.com | ghcr.io | docker.io | gcr.io) ;;
    *) printf '%s\n' "$h" | grep -qxE "$public" || bad "host $h is neither an example domain nor an allowed public site" ;;
  esac
done
pat='(ghcr\.io|docker\.io|quay\.io|gcr\.io|public\.ecr\.aws|registry[A-Za-z0-9.-]*\.[a-z]+|github\.com)/[A-Za-z0-9_.-]+(/[A-Za-z0-9_.-]+)?'
for r in $(scan ':!*.go' ':!go.mod' ':!go.sum'); do
  printf '%s\n' "$r" | grep -qE "^($allowed_paths)" || bad "reference $r is not an allowed registry or owner path"
done

# The owner's real domain stays out of the repo (the pattern is split so this file does not match itself).
real="sz""ymon""rich""ert"
hits=$(git ls-files -z | xargs -0 grep -IilE "$real" || true)
[ -z "$hits" ] || bad "real owner domain in: $hits"

# Words that must not appear anywhere in tracked files (real names, account names): one per line in
# the untracked, gitignored .hygiene-forbidden, so no real name has to be written into the repo.
# The check is skipped when the file is absent.
if [ -f .hygiene-forbidden ]; then
  while IFS= read -r word || [ -n "$word" ]; do
    [ -n "$word" ] || continue
    hits=$(git ls-files -z | xargs -0 grep -IilF -e "$word" || true)
    [ -z "$hits" ] || bad "a forbidden word from .hygiene-forbidden is in: $hits"
  done <.hygiene-forbidden
fi

mod=$(go list -m)
others=$(go list -m all | awk '{print $1}' | grep -E '^github\.com/szymonrychu/' | grep -vx "$mod" || true)
[ -z "$others" ] || bad "depends on sibling modules: $others"

for f in LICENSE AGENTS.md MEMORY.md ROADMAP.md CHANGELOG.md mise.toml; do
  [ -s "$f" ] || bad "$f missing"
done
for t in install test test:race lint fmt licenses check:chart check:hygiene smoke:image release:snapshot; do
  grep -qE "^\[tasks\.\"?$t\"?\]" mise.toml || bad "mise task $t missing"
done

unpinned=$(grep -hE '^\s*-?\s*uses:' .github/workflows/*.yml | grep -vE '@[0-9a-f]{40}( |$)' || true)
[ -z "$unpinned" ] || bad "actions not pinned by SHA: $unpinned"

[ "$fail" = 0 ] && echo "hygiene ok"
exit "$fail"
