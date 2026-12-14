# Memory

Non-obvious decisions, newest last. Each entry: date, decision, why.

- 2026-12-14: CI and tooling are copied from any-sdd (commit 7f65f57) and trimmed to what a service with no web page, SQLite or CLI client needs; CI installs tools through jdx/mise-action and runs mise tasks, so local and CI toolchains match.
- 2026-12-14: test and vet lines use the build tags `nodynamic,crashtest`; release builds use `nodynamic` only, so crash-test code never ships.
- 2026-12-14: Postgres 16 for the tests is the mise tool `postgres` (16.16). CI pins mise to 2026.12.8 because that version downloads a prebuilt server (5 to 10 seconds on ubuntu and macOS arm64, checked) while mise 2026.7.18 compiles it from source (minutes, needs system libraries). Only the `test` CI job installs it (`MISE_DISABLE_TOOLS=postgres` elsewhere).
- 2026-12-14: the chart fixes one replica and the `Recreate` strategy, and rejects unknown values (schema `additionalProperties: false`): two connectors on one Matrix sync would both answer.
- 2026-12-14: `/readyz` never sends the reason of a failure to the caller, only the fixed text `not ready`; the reason belongs in the log.
- 2026-12-14: `inbound.raw` holds the message text, so a check constraint allows it only beside a body. Whoever withholds or redacts a body must clear `raw` in the same update.
- 2026-12-14: `runs.request_id`, `runs.message_id` and `questions.message_id` get their value from the database when the row is inserted, so a step repeated after a crash sends the same id to kagent.
- 2026-12-14: `store.BindForSend` and `store.FillBinding` write under a savepoint and read the refusal from the name of the violated index, so a race is refused like the plain case and the transaction stays usable. Renaming `bindings_active_room_idx` or `bindings_active_session_idx` breaks it.
- 2026-12-14: `MATRIX_BRIDGE_BOTS` has no default. The old one named a real server, and this repository is public; a deployment with a bridge has to set it.
- 2026-12-14: the temporary test Postgres runs under a shell that reads from a pipe held by the test process, so it stops and removes its files also when the process is killed or a crash point ends it.
- 2026-12-14: the kagent client uses the official SDK a2a-go v2.9.0 for A2A (JSON-RPC transport over our own http.Client without total timeout; its default client has a 3 minute limit) and gRPC with h2c on the same port. `proto/` holds the six kagent v1.0.2 files unchanged, `internal/kagent/gen` the generated code (`buf generate`); the generated code imports the protovalidate module from buf.build, which only registers options.
- 2026-12-14: `kagent.Client` takes a `Clock` (`WithClock`) because the send timeout (90 s), the 3 s poll and the 30 s call limit are tested with `fakekagent.Clock`; real network I/O does not advance `testing/synctest` time.
- 2026-12-14: `Follow` reads `SubscribeToTask` and falls back to `GetTask` every 3 s when the stream ends or fails; it has no timeout of its own (a silent tool call is a silent stream), only the context ends it. AUTH_REQUIRED is mapped to a failed task.
- 2026-12-14: `policy` treats every unknown (list, kind, default policy, trigger, agent name) as no access; `AgentMaySend` and `Decide` return a refusing reason together with any database error. A paused room refuses agent sends unless a run of the room is open, so a running turn still ends.
- 2026-12-14: `store.Set*` take patches (`store.Opt`, field not set keeps the value) so a page save can never switch off `paused` or turn a grant on by writing a stale copy.
