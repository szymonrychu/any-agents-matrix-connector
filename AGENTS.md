# any-agents-matrix-connector agent instructions

Single Go binary that connects Matrix rooms to agent sessions. Read `MEMORY.md` (decisions, with dates and reasons) before working. `ROADMAP.md` is human-owned: do not edit it.

## Layout

All packages are under `internal/` except `cmd/` and `api/`.

- `api/v1alpha1`: the CRD types `AgentMatrixConnector` and `AgentMatrixRoom`
- `cmd/any-agents-matrix-connector`: main
- `internal/app`: runs the process: one sync loop per connector object, the tools, uploads and metrics ports
- `internal/cli`: cobra commands `serve`, `version`; `cli.Root()` builds the tree
- `internal/config`: all settings
- `internal/contract`: types and interfaces shared by the parts; what one part calls of another goes through this. `tools` also uses `matrix` for events and ids, and `files` uses `tools`, `matrix` and `media`. `contracttest` holds fakes
- `internal/objects`: the cache of the two CRDs, Secrets and status
- `internal/operator`: client of the session operator; `fakeoperator` for tests
- `internal/matrix`: the homeserver client, the event parsing and the sync loop; `fakesynapse` is the fake server of the tests
- `internal/prompt`: the prompt templates
- `internal/tools`: the MCP server and the tools; `internal/files`: `matrix_send_file` and the upload address
- `internal/media`, `internal/chunks`, `internal/safetext`: files and texts from strangers
- `internal/policy`: whether a message names the bot
- `internal/metrics`, `internal/errkind`, `internal/health`, `internal/version`: metrics, error kinds for logs, `/healthz` and `/readyz`, build info injected via ldflags
- `internal/crdtest`: envtest with the CRDs; `internal/chartrbac`: what the Role of the chart allows
- `charts/`: the connector and its CRDs; `docs/examples`, `docs/runbook.md`

## Commands

    mise install              # toolchain and modules
    mise run test             # go test with tag nodynamic (fetches the envtest API server 1.37.0)
    mise run generate         # deepcopy code and CRDs from api/v1alpha1
    mise run check:generate   # fails when the generated files are stale
    mise run test:race        # the same under -race (cgo on, needs a C compiler)
    mise run lint
    mise run fmt
    mise run licenses
    mise run check:chart      # the chart renders and release.yml publishes both charts
    mise run check:hygiene
    mise run smoke:image IMAGE
    mise run release:snapshot # needs Docker

Build with `CGO_ENABLED=0`. Tests, vet and release builds use the build tag `nodynamic`.

## Conventions

- The repository is public: no real host name, room id, user id, name or secret anywhere, also not in tests, commits and pull requests. Use `example.com`.
  Use generic names (`Alice Example`, `assistant`). `check:hygiene` also fails on every word listed (one per line) in `.hygiene-forbidden` in the repo root, a gitignored file that each developer keeps locally with the real names and account names to keep out; the check is skipped when the file is absent.
- TDD; test observable behaviour only, one test per behaviour, table-driven variants. Tests use fake servers and envtest, never a real system and never a skip.
- Settings are environment variables.
- The chart must never block an uninstall or a deletion: no finalizer, no webhook, no hooks.
- Logs carry ids, sizes and reason codes, never message text, names, tokens or upload addresses.
- No em dashes, smart quotes, arrows or decorative Unicode. Plain hyphens and straight quotes.
- Conventional commit titles. Add a line under `## Unreleased` in `CHANGELOG.md` and a line in `MEMORY.md` for non-obvious decisions.
- Before each commit: `gitleaks git --pre-commit --staged --redact --no-banner`. Never skip hooks.
- GitHub Actions are pinned by full commit SHA with a version comment.
- Merge main into a branch, do not rebase it.

## Releases

A push to main that passes `ci` makes `tag.yml` tag the newest `## vX.Y.Z - date` section of `CHANGELOG.md` if that tag does not exist, and start `release.yml`, which publishes linux zips, SBOMs and the image to `ghcr.io/szymonrychu/any-agents-matrix-connector` and both charts to `oci://ghcr.io/szymonrychu/charts`. To release, move the `## Unreleased` entries into a new `## vX.Y.Z - date` section.
