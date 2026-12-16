# kagent-matrix-connector agent instructions

Single Go binary that connects Matrix rooms to kagent agents. Read `MEMORY.md` (decisions, with dates and reasons) before working. `ROADMAP.md` is human-owned: do not edit it.

## Layout

All packages are under `internal/` except `cmd/` and `api/`.

- `cmd/kagent-matrix-connector`: main
- `api/v1alpha1`: API types of the CRDs MatrixConnector, MatrixRoom and MatrixAccessRule (markers and CEL are the validation), `RoomName`, `RuleName`; `zz_generated.deepcopy.go` is generated; schema tests in `schema_test.go`
- `internal/cli`: cobra commands `serve`, `migrate`, `version`; `cli.Root()` builds the tree
- `internal/config`: all settings, one struct per component
- `internal/contract`: types and interfaces shared by the components; a component imports this, not another component
- `internal/crash`: crash points for tests, no-ops without the build tag `crashtest`
- `internal/settings`: the one seam to the configuration (`Source` gives an immutable `Snapshot`, `Writer` changes it); `Tables` (tables plus environment values) and `Memory` (tests); no other package names the configuration tables
- `internal/settings/kube`: the `settings.Store` on the cluster objects (`Open`, `Findings`, `Generations`); reading in `store.go` and `build.go`, writes in `write.go`, fields owned by git in `managed.go`, the enum conversions in `enums.go`
- `internal/settings/configmove`: the one-time move of the tables into the cluster objects and the way back (`Migrate`, `Export`, `ExportToDatabase`); the only code besides `internal/settings` that names the configuration tables, so it lives under it
- `internal/settings/settingstest`: the conformance suite `Run` that every implementation passes, and `Tables` for tests
- `internal/status`: the working process writes the status and events of the objects (`Reconciler`); conditions in `compute.go`
- `internal/store`: schema (`migrations/`), one struct per table, shared queries (`RuleNumber` gives the number of a rule object); `storetest.New` gives a test its own database
- `internal/roomactions`: allow, block, approve and reject of a chat or request, and the people that wait; the page and the API both call it
- `internal/api`: the JSON API (`API_ADDR`, on only with `API_CALLERS`): caller proof (`caller.go`), actor proof (`actor.go`), the two limits of a session (`limits.go`), chats and requests (`chats.go`, `requests.go`, `items.go`), decisions (`actions.go`), alerts (`alerts.go`)
- `internal/jwtkeys`: paced, watched reading of signing keys, and the asymmetric algorithms; shared by the page login and the API
- `internal/safetext`: cleaning and cutting of text chosen by strangers
- `internal/health`: `/healthz` and `/readyz` handler
- `internal/version`: build info injected via ldflags
- `internal/crdtest`: `crdtest.New` gives a test a real API server (envtest) with the generated CRDs and its own namespace; `TestMain` calls `crdtest.Run` (or `crdtest.Stop` after several runs)
- `internal/chartrbac`: test only; renders the chart with helm, applies it with server-side apply to envtest and checks with the rendered Role what the pod's ServiceAccount may do (needs `helm` on the PATH)
- `charts/kagent-matrix-connector`: Helm chart
- `charts/kagent-matrix-connector-crds`: Helm chart with the generated CRDs (do not edit `templates/`, run `mise run generate`)

## Commands

    mise install              # toolchain, Postgres 16 and modules
    mise run test             # go test with tags nodynamic,crashtest (fetches the envtest API server 1.37.0)
    mise run generate         # deepcopy code and CRDs from api/v1alpha1
    mise run check:generate   # fails when the generated files are stale
    mise run test:race        # the same under -race (cgo on, needs a C compiler)
    mise run test:critical
    mise run lint
    mise run fmt
    mise run licenses
    mise run check:chart      # both charts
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
