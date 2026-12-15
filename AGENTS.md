# kagent-matrix-connector agent instructions

Single Go binary that connects Matrix rooms to kagent agents. Read `MEMORY.md` (decisions, with dates and reasons) before working. `ROADMAP.md` is human-owned: do not edit it.

## Layout

All packages are under `internal/` except `cmd/`.

- `cmd/kagent-matrix-connector`: main
- `internal/cli`: cobra commands `serve`, `migrate`, `version`; `cli.Root()` builds the tree
- `internal/config`: all settings, one struct per component
- `internal/contract`: types and interfaces shared by the components; a component imports this, not another component
- `internal/crash`: crash points for tests, no-ops without the build tag `crashtest`
- `internal/store`: schema (`migrations/`), one struct per table, shared queries; `storetest.New` gives a test its own database
- `internal/health`: `/healthz` and `/readyz` handler
- `internal/version`: build info injected via ldflags
- `charts/kagent-matrix-connector`: Helm chart

## Commands

    mise install              # toolchain, Postgres 16 and modules
    mise run test             # go test with tags nodynamic,crashtest
    mise run test:race        # the same under -race (cgo on, needs a C compiler)
    mise run test:critical
    mise run lint
    mise run fmt
    mise run licenses
    mise run check:chart
    mise run check:hygiene
    mise run smoke:image IMAGE
    mise run release:snapshot # needs Docker

Build with `CGO_ENABLED=0`. Tests and vet use the build tags `nodynamic,crashtest`; release builds use `nodynamic` only.

## Conventions

- The repository is public: no real host name, room id, user id, name or secret anywhere, also not in tests, commits and pull requests. Use `example.com`.
  Use generic names (`Alice Example`, `assistant`). `check:hygiene` also fails on every word listed (one per line) in `.hygiene-forbidden` in the repo root, a gitignored file that each developer keeps locally with the real names and account names to keep out; the check is skipped when the file is absent.
- TDD; test observable behaviour only, one test per behaviour, table-driven variants. Tests use a real Postgres, never a mock and never a skip.
- Settings are environment variables.
- Logs carry ids, sizes and reason codes, never message text, names, notes, tokens or upload addresses.
- No em dashes, smart quotes, arrows or decorative Unicode. Plain hyphens and straight quotes.
- Conventional commit titles. Add a line under `## Unreleased` in `CHANGELOG.md` and a line in `MEMORY.md` for non-obvious decisions.
- Before each commit: `gitleaks git --pre-commit --staged --redact --no-banner`. Never skip hooks.
- GitHub Actions are pinned by full commit SHA with a version comment.
- Merge main into a branch, do not rebase it.

## Releases

A push to main that passes `ci` makes `tag.yml` tag the newest `## vX.Y.Z - date` section of `CHANGELOG.md` if that tag does not exist, and start `release.yml`, which publishes zips, SBOMs and the image to `ghcr.io/szymonrychu/kagent-matrix-connector` and the chart to `oci://ghcr.io/szymonrychu/charts`. To release, move the `## Unreleased` entries into a new `## vX.Y.Z - date` section.
