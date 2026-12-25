# Memory

Non-obvious decisions, newest last. Each entry: date, decision, why.

- 2026-12-14: CI and tooling are copied from any-sdd (commit 7f65f57) and trimmed to what a service with no web page needs; CI installs tools through jdx/mise-action and runs mise tasks, so local and CI toolchains match.
- 2026-12-14: `/readyz` never sends the reason of a failure to the caller, only the fixed text `not ready`; the reason belongs in the log.
- 2026-12-14: HEIC is decoded by gen2brain/heic (WebAssembly run by wazero, build tag `nodynamic`): no cgo and no libheif, it applies the rotation box itself, and `CGO_ENABLED=0` builds and tests work. The test files are made from a synthetic gradient with the macOS encoder (`sips`).
- 2026-12-14: the size of a WebP and of a GIF is read by our own header parsers before any decoder runs, because x/image allocates the alpha plane from the VP8X canvas and image/gif allocates a frame from its own descriptor, both before they could refuse a file.
- 2026-12-14: the HEIC decoder reports the size of the ispe box but decodes what the file codes (checked: every ispe set to 64x48 still decoded 4100x4146), so `heicPixels` reads the ispe, HEVC parameter set, grid and overlay sizes from the file and `PrepareInbound` judges the largest; at most 2 HEIC decodes run at once. A HEIC that cannot be read this way is refused.
- 2026-12-15: tool refusals are `*contract.ToolError`s returned by a handler; `tools.Guard` and the server turn them into an error result with JSON `{code, message}`, and raw errors and panics into code `internal`.
- 2026-12-16: the CRDs live in `api/v1alpha1` (the one package outside `internal/`, so other modules can import the types). The group is the constant `Group` and, because controller-gen needs a literal, the marker `+groupName`; a test keeps them equal.
- 2026-12-16: the schema tests need the API server binaries: the mise test tasks set `KUBEBUILDER_ASSETS` from `setup-envtest use 1.37.0`; `crdtest.New` fails without it (never skips), and a package that uses it calls `crdtest.Run` in `TestMain` to stop the server.
- 2026-12-16: the cache of the objects has a config of its own without a request timeout: a timeout would cut the watches.
- 2026-12-24: no database. The place in the message stream is account data of the bot (one entry per connector object, two may share an account), messages and history are Matrix, the queue and seen ids are the operator, the rest is memory.
- 2026-12-24: the sync loop is our own, on the mautrix HTTP layer: mautrix's `Sync` saves the position before the events are handled. The position is saved only after the messages before it were posted, or their room is held.
- 2026-12-24: the room of a tool call comes from the gateway's `X-Aaso-*` headers, checked against the operator with the pool token. They are trusted only together with the tools token. So no tool takes a room.
- 2026-12-24: the upload address is signed with a key made at start, so nothing is stored and a restart ends the open addresses. It needs no header: the agent's gateway swaps `Authorization` only when a request has one. The command uses `--fail-with-body`, so the agent sees the 413 with the limit.
- 2026-12-24: files the agent sends are streamed to Matrix as they are, so pictures keep their metadata, GPS too.
- 2026-12-24: the chart has no finalizer, webhook or hooks: it must never block an uninstall or a deletion. `AgentMcpServer` and `AgentHttpEgress` are not in it, because the operator will refuse deleting them while sessions use them; they belong with the Agents.
- 2026-12-24: the chart checks `secrets`, `namespaces` and `gatewayFrom` with `if not`, not `required`: `required` lets an empty list through, and empty `resourceNames` opens every Secret.
- 2026-12-24: the account data holds the last posted or ignored event of each room beside the position, and every room new to the loop is read back to it. So no hold is stored in a status, and the read receipt, which other clients of the account can move, counts only without a saved position. The position does not move while a joined room cannot be read; a held room does not hold it back.
- 2026-12-24: a catch-up reads all event types and does not stop at an old timestamp: the receipt can be on a reaction, and bridges and other servers set their own times.
- 2026-12-24: `roomID` is immutable: a living session is keyed `matrix/<object>` and would follow the object to another room.
- 2026-12-25: the filter for `/` and `@` acts only where Claude Code would (owner). `/` is judged on the finished prompt; a `/` the template itself starts with is told apart by filling the templates with stand-ins.
- 2026-12-25: Claude Code 2.1.346 takes `@` only at the start, after white space or after U+3001, U+3002, U+FF01, U+FF1F; a backslash in front stops it (checked against a mock API, print mode). Bare names are left, so `@Makefile` still attaches.
- 2026-12-25: `!` is not checked (owner). Coming operator versions no longer block it, so only the fixed text in front keeps it from running: every built in template starts with fixed text, never with a stranger's field.
