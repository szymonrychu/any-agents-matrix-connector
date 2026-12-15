# Changelog

## Unreleased

### Added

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

## v0.0.1 - 2026-12-14

First release: the repository skeleton.

### Added

- `kagent-matrix-connector serve` listens on `METRICS_ADDR` (default `:9090`) and answers `/healthz` and `/readyz`; `migrate` is a placeholder that does nothing yet; `version` prints the build.
- Helm chart `kagent-matrix-connector`: one replica with the `Recreate` strategy, a `migrate` init container, ports `tools` (8080), `page` (8081) and `metrics` (9090), probes on 9090, a hardened pod (non-root, read-only root filesystem, no capabilities, `RuntimeDefault` seccomp, no service account token), settings from `env` and `secretEnv`, `DATABASE_URL` from `databaseUrl`, an optional ServiceMonitor.
- CI (lint, test and race on Linux and macOS against a mise-built Postgres 16, licenses, release dry run, chart, hygiene, gitleaks), and tag and release workflows publishing zips, SBOMs, the image and the chart to GHCR.
