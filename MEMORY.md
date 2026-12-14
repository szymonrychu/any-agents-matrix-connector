# Memory

Non-obvious decisions, newest last. Each entry: date, decision, why.

- 2026-12-14: CI and tooling are copied from any-sdd (commit 7f65f57) and trimmed to what a service with no web page, SQLite or CLI client needs; CI installs tools through jdx/mise-action and runs mise tasks, so local and CI toolchains match.
- 2026-12-14: test and vet lines use the build tags `nodynamic,crashtest`; release builds use `nodynamic` only, so crash-test code never ships.
- 2026-12-14: Postgres 16 for the tests is the mise tool `postgres` (16.16). CI pins mise to 2026.12.8 because that version downloads a prebuilt server (5 to 10 seconds on ubuntu and macOS arm64, checked) while mise 2026.7.18 compiles it from source (minutes, needs system libraries). Only the `test` CI job installs it (`MISE_DISABLE_TOOLS=postgres` elsewhere).
- 2026-12-14: the chart fixes one replica and the `Recreate` strategy, and rejects unknown values (schema `additionalProperties: false`): two connectors on one Matrix sync would both answer.
- 2026-12-14: `/readyz` never sends the reason of a failure to the caller, only the fixed text `not ready`; the reason belongs in the log.
