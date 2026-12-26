# Changelog

## v0.6.0 - 2026-12-26

Upgrade the CRD chart too: `AgentMatrixConnector` has the new field `owners`.

### Added

- `owners` of `AgentMatrixConnector`: the exact user ids whose messages are marked as from an owner. Templates have `.sender.id` and `.sender.owner`.

### Changed

- The built in prompts start with `Message of an owner:` or `Message, not from an owner:` and print the text and caption as one JSON string. The built in `startPrompt` no longer puts a second header before a reply or file of a built in template. Once you rely on the mark, every template of your own must start with fixed text or with its own `.sender.owner` statement. Commands typed raw carry no mark.
- `json` also escapes DEL and the C1 control characters, U+0085 among them, and puts `\` before an `@` that would attach a file in what it prints, unless the room has `enableAtCommands`.
- `.eventId` is cleaned and cut like the other one line fields.

## v0.5.4 - 2026-12-26

No CRD change.

### Changed

- Upgraded Go to 1.27.5, `mautrix` to v0.34.0 and the build tools. `mautrix` now reads JSON more strictly, so the connector decodes rooms, messages and syncs itself: one odd event (invalid UTF-8, a repeated name) does not stop a sync.

## v0.5.3 - 2026-12-25

No CRD change.

### Changed

- Upgraded `jsonschema-go`, which validates the arguments of the MCP tools, to v0.4.4: fixes around `json.Number` and reference cycles.

## v0.5.2 - 2026-12-25

No CRD change.

### Fixed

- An invisible character no longer gets a file reference, a subagent or a slash command past the filter. Claude Code drops such characters (control, format, default ignorable and variation selectors) before it reads the prompt, and turns U+0085 into a new line. The text itself reaches the agent unchanged apart from the added `\`.

## v0.5.1 - 2026-12-25

Upgrade the CRD chart too: the description of `enableAtCommands` changed.

### Fixed

- With `enableAtCommands` off, `@agent-name` and `@"name (agent)"` in a message no longer start a subagent. The flag covers files and subagents.
- The 5 minutes for a quoted message that cannot be read are counted once for a room, not once for each reply.

## v0.5.0 - 2026-12-25

Upgrade the CRD chart first, or the new fields are dropped.

### Added

- `mentionWords` of a room, with `trigger: Mention`.
- A reply to a message of the bot counts, and a reply carries the quoted message.
- `replyPrompt` and `filePrompt` on the connector and the room.
- `enableSlashCommands` and `enableAtCommands` on a room, off by default.
- `enableExclCommands` on a room, off by default: a message that starts with `!` is typed as it is, without a template. It runs only with a session operator that lets `!` through (a version after 0.12.0); with older ones it arrives as text.

### Changed

- Every room: replies and files get new prompt texts. A `followupPrompt` of your own no longer applies to them; set `replyPrompt` and `filePrompt`.
- Every room with the built in prompts: later messages name `matrix_history`.
- `Mention` rooms: the typed display name of the bot now triggers, and so does a reply to the bot from a client that does not name it. A reply to somebody else counts as a real mention only by the link of a picked name.
- A reply costs one more call to the homeserver.
- By default a prompt that starts with a command gets a note in place of its `/`, and an `@` before a path (with `/`, `~`, `.` or a common file ending) reaches Claude Code as `\@`.
- With `enableExclCommands` off, `!` is not checked: a template of your own must not start with `{{ .text }}` or another field a stranger can write, because coming versions of the session operator no longer block `!`.

## v0.4.0 - 2026-12-24

### Changed

- Renamed to `any-agents-matrix-connector`: module, binary, image, charts and archives. No compatibility with the old names, settings or objects.
- Releases are built for linux only.
- The chart renders Roles for the listed namespaces, a Service with the ports 8080 (tools), 8081 (file uploads) and 9090 (metrics), and with `networkPolicy.enabled` a plain `NetworkPolicy` for ingress.

### Added

- The CRDs `AgentMatrixConnector` and `AgentMatrixRoom`: rooms feed a `SessionPool` of any-agents-session-operator. `roomID` of a room object cannot be changed.
- A room that cannot be joined or read, and a pool that is missing, stop only the rooms concerned; their messages are caught up later, also after a restart.
- MCP tools `matrix_send`, `matrix_send_file`, `matrix_react`, `matrix_attachment` and `matrix_history`, for the room of the calling session.
- File uploads with curl to a one-time address.
- Metrics `amc_*`.

### Removed

- kagent, the admin page, the JSON API, the database and everything that needed them.

## v0.3.0

### Removed

- Migration 0006 drops the tables `access_rules`, `room_settings`, `settings` and `agent_permissions`. It stops with "install 0.2.0 first" and drops nothing when one of them holds settings (a `settings` row with no default agent and no preamble counts as empty) and the mark in `config_migration` is missing, so whoever comes from 0.1.2 installs 0.2.0 first. `access_rule_ids` and `config_migration` stay. There is no way down. Rolling back to 0.2.0 needs no restore (checked: 0.2.0 runs on the migrated database); rolling back to 0.1.2 needs the `pg_dump -Fc` backup taken before the upgrade, and a restore of any kind may answer messages a second time (runbook).
- The commands `config migrate` and `config export-to-database`, the check at the start of `serve` for configuration that was not moved, the init container `config-migrate` of the chart, `internal/settings/configmove` and the tables store of `internal/settings`. `config export` stays.

### Fixed

- Messages of controller-runtime and client-go (errors included) were dropped with "log.SetLogger(...) was never called"; every command now sends them to the JSON log at the configured level.

### Changed

- Runbook: the sections on the dry run, the move, the compare and the way back to 0.1.2 are replaced by the upgrade path (through 0.2.0, backup checked by a restore) and the way back after 0.3.0 (to 0.2.0 and to 0.1.2); Jobs run by hand need `runAsUser` and `runAsGroup` 65532.

## v0.2.0

### Added

- A JSON API for any-agents on `API_ADDR` (`:8082`), on only when `API_CALLERS` is set: chats and requests that wait, allow, block, approve, reject, and `POST /alerts`. The caller is a ServiceAccount token (audience `kagent-matrix-connector-api`, exact subject, checked offline with the cluster keys); the actor is proven from `X-Actor-Token` alone, a Keycloak person token or a kagent session token (with `X-Actor-Started-By`). A session may not allow a chat or approve a request when it, one that started it, or its agent serves, has served or asked for another chat; the owner's room is the only exception.
- Alerts: migration 0005 (`alerts`), one outbound notice per key, a limit per hour; agents read only "Alert from any-agents" and the link, the owner reads the text. Settings `API_*` are in the README.
- `internal/roomactions` (the four decisions, shared with the page), `internal/jwtkeys`, `internal/safetext`.
- `serve` reads its settings from the `MatrixConnector`, `MatrixRoom` and `MatrixAccessRule` objects (`POD_NAMESPACE`, `CONNECTOR_NAME`): not ready, and nothing answered, until the first snapshot; no fallback to the tables; it refuses to start while the old tables hold configuration that was not moved.
- The working process writes the status and conditions of every object (only differences, `observedGeneration` from the snapshot in use) and events `TurnTimedOut`, `TurnFailed`, `AgentMissing`, `AccessDenied`, `Paused`, `Resumed` on changes only; metric `kmc_config_age_seconds`.
- Chart: its own ServiceAccount with a projected token (one hour), one Role in the release namespace (`get, list, watch, create, update, patch, delete` on the three kinds, `get, update, patch` on their status, `create, patch` on `events.k8s.io` events; no Secrets, no ClusterRole) and its RoleBinding; `CONNECTOR_NAME` and `POD_NAMESPACE` in the pod.
- Chart: `connector.spec` renders the `MatrixConnector` object named like the release, always, as given and with no default added.
- Chart: init container `config-migrate` (`config migrate`) after `migrate`, with the same ServiceAccount, settings and hardening.
- Chart: `api.enabled` opens port 8082 and its Service port; `API_CALLERS`, `API_PERSON_CLIENTS`, `API_ALERT_LINK_PREFIX` and `API_ALERTS_PER_HOUR` are settings, `API_ADDR` is fixed.
- Chart: `networkPolicy.enabled` (off by default) renders Cilium policies for the API server and port 8082; the lists for everything else are required.
- `release.yml` also publishes `kagent-matrix-connector-crds`, with the same version as the connector chart.
- `scripts/check-chart.sh` proves rights, object, init containers, refusals, API port, network policies and the release steps; `internal/chartrbac` applies the rendered objects to envtest and checks what the ServiceAccount may do.
- Runbook: install order, dry run, move, compare, the way back to 0.1.2, restore from `config export`, and a table of every condition.
- `config migrate [--dry-run] [--show-values] [--again]` moves rules, rooms, default agent, preamble and agent rights from the tables into the cluster objects (migration 0004, table `config_migration`, holds the mark). It holds the lock of the working process, keeps the number of every rule, never overwrites an object with other content, and sets the mark only after every field was compared. `--dry-run` takes no lock and writes nothing.
- `config export` writes the objects as YAML; `config export-to-database` is the way back to release 0.1.2 (lists what 0.1.2 cannot hold).
- The time limit of a turn can be set per room and per agent in the settings source: the room's, else the agent's, else the connector's, fixed when the turn starts and stored as the deadline when kagent takes the message. The tables and the environment give no per-room or per-agent value yet, so every turn takes the connector's.
- `settingstest.Run`, one conformance suite that every settings implementation passes, and a test that keeps the configuration tables named only in `internal/settings`, `internal/store` and the migrations.
- `internal/settings/kube`, a third `settings.Store` that keeps the configuration in the cluster objects: a cache of the three kinds in one namespace, the whole snapshot rebuilt and swapped on a change (the snapshot before the first build says `ErrUnavailable`, afterwards the last good one, also when the API server is away), findings per object (duplicate, preamble that does not render, limits that contradict, a connector object that is not the instance's) and the generation seen per object for the status of the next release. It is not used by `serve` yet.
- Writes to the objects read the object fresh, update it with its resourceVersion as field manager `kagent-matrix-connector`, find it by `spec.roomID` or by list, kind and value, wait up to 5 seconds until the own snapshot has the change, refuse fields that git (server-side apply) owns with `ErrManagedElsewhere` (pausing and adding a deny rule always work), and record `changed-by` and `changed-from` annotations from `settings.WithActor`.
- Migration 0003 adds `access_rule_ids`, the number of each rule object (above every number that `access_rules` gave, never used again), and `store.RuleNumber`.
- The page says "This value is set in git. Change it there." for a value that git owns, answers 503 "Not saved" when the cluster cannot be reached, and passes the login's subject as the actor of each change. Its tests that change settings now run on both settings stores.
- API types `v1alpha1` of three CRDs in group `matrix.szymonrychu.github.io`: `MatrixConnector` (`mxc`), `MatrixRoom` (`mxr`) and `MatrixAccessRule` (`mxa`), with validation by markers and CEL (value format per kind as `policy.ValidateRule`, fixed fields, time limits 1m to 24h, notes limits), helpers `RoomName` and `RuleName`.
- Chart `kagent-matrix-connector-crds` with the generated CRDs (`helm.sh/resource-policy: keep`); `mise run generate` writes them and the deepcopy code, `mise run check:generate` (in the lint job) fails when they are stale.
- Schema tests against a real API server (envtest 1.37.0, `internal/crdtest`); `mise run test` fetches the server binaries through setup-envtest.

### Changed

- The moved environment variables are gone from the configuration; `serve` logs one warning with the names of those still set. The room commands use the objects, and `room pause` waits up to 10 seconds for `observedGeneration` before it empties the queue.
- The chart refuses the settings that moved into `connector.spec` (`MATRIX_DEFAULT_POLICY`, `MATRIX_GROUP_TRIGGER`, `MATRIX_OWNER_ROOM`, `MATRIX_RUN_TIMEOUT_SECONDS` and the rest of the list in the runbook) and names the new field.
- Configuration is read through one seam, `internal/settings`: a `Source` gives an immutable `Snapshot` (connector values, room settings, access rules, agent rights, turn time limits) and a `Writer` changes it. The tables and the environment values stay the only backing; nothing in the schema or the settings changed, and the page keeps its addresses, forms and texts.
- A decision takes one snapshot and uses it to its end, and the limits are read from it at each decision instead of being copied at start (the retention is read at each daily pass).
- Writes that shared a transaction with state are ordered so that a crash in between never opens a chat too early and never answers in a paused room: allow sets the room settings first, the allow rule last, then the accept request; pause stores the pause before it ignores the waiting messages; take-over and import store the settings before the messages and the notes. Each step can be repeated.
- Unblocking a chat checks the rule and deletes it in two steps, without the room lock.

## v0.1.2 - 2026-12-15

Migration 0002 only adds a table, so v0.1.1 still runs on the migrated database (rollback is safe).

### Fixed

- A room the bot is only invited to shows the inviter's name for it on the page, as their claim beside the room id and the inviter. The name is cleaned (no control or bidirectional characters, at most 100 characters), kept in its own table `room_invites` (migration 0002, which leaves `rooms` alone) and cleared on join and leave; `rooms.name`, the tools and the CLI never see it.
- `docs/runbook.md` calls the binary as `/kagent-matrix-connector`, the path in the image.

## v0.1.1 - 2026-12-15

### Fixed

- `room pause --wait` also waits for pending agent posts, not only for the answers in progress.
- Logs carry the error kind only, never the error text, at the places where it could hold message content.
- `chat_rooms` leaves the bridge bots out of a hidden room's name, as the prompt does.
- `chat_room_request` offers pseudonym candidates in hidden rooms and gives one refusal for unusable room ids.
- A new run without a task yet ends the turn of the run before it, so a stale task no longer holds the room.
- `chat_notes_update` and room requests follow the same ended-turn rule and the send policy as the other chat tools.
- `room take-over` clears the media columns together with the body and the raw event.
- The chart sets `terminationGracePeriodSeconds`, and the render check covers it.
- `room import` exits 2 on invalid input.
- The hygiene check reads a local list of forbidden words, and the tests no longer hold real names.

## v0.1.0 - 2026-12-15

First working release: the connector as one service.

### Added

- `serve` runs all parts together: the sync, the turn engine, the outbox, the chat, file, history and room-request tools, the workers, the owner's page and the metrics. One process works at a time through a Postgres advisory lock; a second one waits, alive and not ready. At the start the token is checked against `MATRIX_USER_ID` and `MATRIX_DEVICE_ID` (exit 78 when it belongs to another), the open runs go on, then the sync starts. A refused token or a lost lock ends the process with exit code 1. The listeners have read, write and idle time limits. The bridge's management room is joined when the bot is invited to it.
- `/metrics` on `METRICS_ADDR`: `kmc_sync_last_success_timestamp_seconds`, `kmc_sync_skipped_total`, `kmc_outbound_oldest_pending_seconds`, `kmc_outbound_unclear_total`, `kmc_run_oldest_starting_seconds`, `kmc_foreign_posts_total`, `kmc_turns_total`, `kmc_turn_duration_seconds`, `kmc_inbound_total`, `kmc_sends_total`. `/readyz` needs the lock and a recent sync.
- Room commands: `room list`, `room import` and `room export` (settings and notes as JSON), `room take-over --after-event` (allow the room and answer every message after the given one, with no queue limit; an unknown event changes nothing and exits 2) and `room pause [--wait]` (stop the answers and print the messages nobody will answer; the wait has its own bound).
- Retention: settled messages, runs, posts, sends, released bindings and attachment fetches older than `MATRIX_RETENTION_DAYS` are deleted once a day.
- `docs/runbook.md`: switch of a room from another connector, rollback, token rotation in two places, stuck outbox.
- End-to-end tests against the binary with a fake Synapse and a fake kagent: the flow, a crash at each of ten steps, isolation of two rooms, the switch drill, the single instance.
- The owner's page (`/matrix/`, plain HTML without JavaScript): chats with the people waiting, allow a chat with its agent in one click, settings, new conversation, rules, people, messages, agent rights and the decisions on room requests. It checks the Keycloak token itself on every request.
- Room requests: the tool `chat_room_request` (open, invite, accept, status) stores what an agent asks for, the owner decides (`roomreq.Decide`), and the worker carries out only decided requests through the Messenger bridge client and Matrix; the accept event goes through the outbox, and a room is never made twice.
- Matrix client and sync loop: one /sync response is stored with its position in one transaction (a message is stored once, also across a crash), limited timelines are backfilled, own posts from another device are counted, and media goes through the authenticated endpoints.
- `kagent-matrix-connector migrate` creates the database schema; it needs `DATABASE_URL` only.
- Settings of all components with checks; a missing or wrong one ends the process with exit code 78.
- Client of kagent: turns over A2A, sessions, agents and the identity lookup of tool calls over gRPC, with a fake controller for tests.
- Prompt texts and rendering, splitting of long messages, and conversion of photos and files (JPEG, PNG, GIF, WebP, HEIC) with size limits checked before decoding and metadata removal.
- Access rules (deny beats allow, display names only deny), mention and alias detection, paused rooms, the send policy for agents, hidden names with pseudonym checks, and the storage of rules, room settings and agent permissions.
- Turn engine: the new messages of a room become one turn of its agent, every step is stored so a restart goes on without a second turn, the questions of an agent are asked in the room one at a time, approvals are declined, and a turn ends after `MATRIX_RUN_TIMEOUT_SECONDS` of work.
- File upload and download for agents by one-time addresses, fetching of attachments (inline or by address), the `chat_history` tool and the crawler of messages from before the bot joined a room.
- Chat tools for agents (`chat_send`, `chat_react`, `chat_rooms`, `chat_notes_get`, `chat_notes_update`) on a stateless MCP server, and the outbox that posts every message once, in order per room, also after a crash or a lost answer.

### Changed

- A wrong command line (unknown command or flag, no command) exits 2.
- The chart's `values.schema.json` knows every setting: an unknown one, the fixed addresses (`TOOLS_ADDR`, `PAGE_ADDR`, `METRICS_ADDR`) and a missing required setting or Secret fail the render.
- The image smoke test runs `serve` with example settings and no database: `/healthz` 200 and `/readyz` 503; without settings `serve` exits 78.

## v0.0.1 - 2026-12-14

First release: the repository skeleton.

### Added

- `kagent-matrix-connector serve` listens on `METRICS_ADDR` (default `:9090`) and answers `/healthz` and `/readyz`; `migrate` is a placeholder that does nothing yet; `version` prints the build.
- Helm chart `kagent-matrix-connector`: one replica with the `Recreate` strategy, a `migrate` init container, ports `tools` (8080), `page` (8081) and `metrics` (9090), probes on 9090, a hardened pod (non-root, read-only root filesystem, no capabilities, `RuntimeDefault` seccomp, no service account token), settings from `env` and `secretEnv`, `DATABASE_URL` from `databaseUrl`, an optional ServiceMonitor.
- CI (lint, test and race on Linux and macOS against a mise-built Postgres 16, licenses, release dry run, chart, hygiene, gitleaks), and tag and release workflows publishing zips, SBOMs, the image and the chart to GHCR.
- Kube settings: a rule whose number the database cannot give counts at once and gets the number later; `AddRule` returns the stored rule (number 0) when the number cannot be read, and takes another object name when the standard one belongs to another rule; an allow rule that is being deleted stops counting; the cache watches are no longer cut by the call timeout; `Close` waits for the cache. `room import` refuses an agent that is not namespace/name.
