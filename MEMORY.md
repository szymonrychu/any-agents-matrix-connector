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
- 2026-12-14: HEIC is decoded by gen2brain/heic (WebAssembly run by wazero, build tag `nodynamic`): no cgo and no libheif, it applies the rotation box itself, and `CGO_ENABLED=0` builds and tests work. The test files are made from a synthetic gradient with the macOS encoder (`sips`).
- 2026-12-14: images that an agent sends lose their metadata by cutting JPEG segments, PNG chunks and WebP chunks, never by encoding again (Go has no WebP encoder, and the pixels stay as they were); only an Exif orientation survives, as a block of its own, so that a turned photo is still shown upright. HEIC and GIF go out as they are.
- 2026-12-14: the size of a WebP and of a GIF is read by our own header parsers before any decoder runs, because x/image allocates the alpha plane from the VP8X canvas and image/gif allocates a frame from its own descriptor, both before they could refuse a file.
- 2026-12-14: the HEIC decoder reports the size of the ispe box but decodes what the file codes (checked: every ispe set to 64x48 still decoded 4100x4146), so `heicPixels` reads the ispe, HEVC parameter set, grid and overlay sizes from the file and `PrepareInbound` judges the largest; at most 2 HEIC decodes run at once. A HEIC that cannot be read this way is refused.
- 2026-12-14: control characters and line breaks are removed from every attribute value and from the variables of a preamble template (which are also escaped); message bodies keep line breaks and tabs.
- 2026-12-14: `policy` treats every unknown (list, kind, default policy, trigger, agent name) as no access; `AgentMaySend` and `Decide` return a refusing reason together with any database error. A paused room refuses agent sends unless a run of the room is open, so a running turn still ends.
- 2026-12-14: `store.Set*` take patches (`store.Opt`, field not set keeps the value) so a page save can never switch off `paused` or turn a grant on by writing a stale copy.
