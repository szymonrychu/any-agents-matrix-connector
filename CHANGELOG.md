# Changelog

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
