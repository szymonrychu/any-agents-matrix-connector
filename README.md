# any-agents-matrix-connector

Connects Matrix rooms to agent sessions of [any-agents-session-operator](https://github.com/szymonrychu/any-agents-session-operator). A message in a room becomes a message for a `SessionPool`, and the agent answers in that room with a tool. Chats of a bridge (for example Messenger) work the same way, because the bridge shows them as Matrix rooms.

It is one Go process. It keeps no database: the messages and its place in them are in Matrix, the queue is in the operator, and the settings are custom resources.

## How it behaves

- Only rooms with an `AgentMatrixRoom` count. All others are ignored.
- One session per room while it lives. After the pool's `idleTimeout` the next message starts a new one, which knows nothing of the old one and reads older messages with `matrix_history`.
- The agent answers only through the tools. Nothing else reaches the room.
- Messages of the bot, of its shape on the bridge, of the bridge itself, and of senders not in `allowedSenders` are ignored. Edits and deletions of a posted message are ignored.
- While the connector or the operator is down, Matrix keeps the messages, and the connector goes on where it stopped.
- Encrypted rooms are not supported.

## Install

Needed: any-agents-session-operator with `spec.sessionHeaders` on `AgentMcpServer`. In the values of the operator, add the namespace of the connector to `serviceNamespaces`, and let the connector's pods into the API with `networkPolicy.apiIngressFrom` (label `app.kubernetes.io/name: any-agents-matrix-connector`).

Install the CRD chart first, then the connector:

    helm upgrade --install any-agents-matrix-connector-crds oci://ghcr.io/szymonrychu/charts/any-agents-matrix-connector-crds --version <version> -n matrix
    helm upgrade --install any-agents-matrix-connector oci://ghcr.io/szymonrychu/charts/any-agents-matrix-connector --version <version> -n matrix -f values.yaml

Values (see [values.yaml](charts/any-agents-matrix-connector/values.yaml) for all):

    operator:
      url: http://<operator>-api.<namespace>.svc.cluster.local:8080
    namespaces: [sessions]            # where the objects, their Secrets and the pools are
    secrets: [matrix-bot, chat-token] # the only Secrets the connector may read
    tools:
      auth:
        token:
          secretFrom: {name: matrix-tools, value: token} # or value: <random text>
    networkPolicy:
      enabled: true
      gatewayFrom:                    # the operator's MCP gateway
        - namespaceSelector:
            matchLabels: {kubernetes.io/metadata.name: agents}
          podSelector:
            matchLabels:
              app.kubernetes.io/name: any-agents-session-operator
              app.kubernetes.io/component: mcp-gateway

| Port | What | With `networkPolicy.enabled`, open to |
|---|---|---|
| 8080 | MCP tools, `/mcp`, with `Authorization: Bearer <token>` | `networkPolicy.gatewayFrom` |
| 8081 | file uploads, `PUT /files/<token>` | session pods of `namespaces` |
| 9090 | `/metrics` (`amc_*`), `/healthz`, `/readyz` | `networkPolicy.metricsFrom` |

`secrets` holds the bot token Secret of each connector object and `<pool>-token` of each pool that a room uses. The token of the tools is needed in two places with the same text: in the release namespace for the connector, and in the namespace of the Agents for the `AgentMcpServer`.

## The objects

[docs/examples/messenger.yaml](docs/examples/messenger.yaml) has a full set. Create the connector first, then the rooms. A room object that is added later starts at that moment: older messages do not reach the agent. On the first start the connector goes on after the bot's last read message; from then on it keeps its place in each room itself, so another client that marks messages as read changes nothing.

`AgentMatrixConnector` (`amc`) is one Matrix account: `homeserverURL`, `userID`, `accessTokenSecretRef`, `bridge.botIDs` and `bridge.selfIDs` for bridged chats, `startPrompt` and `followupPrompt`, and `owners`: the exact user ids whose messages are marked as from an owner.

`AgentMatrixRoom` (`amr`) is one room: `connectorRef`, `roomID`, `poolRef`, `trigger` (`All` or `Mention`), `allowedSenders`, and prompts that win over those of the connector, plus `mentionWords`, `enableSlashCommands`, `enableAtCommands` and `enableExclCommands`.

`roomID` cannot be changed: make another object. The session of a room is named after its object, so an object deleted and made again under the same name for another room would be joined by a session that is still living. Give it another name, or delete that session first.

### What reaches the agent

With `trigger: All`, every message. With `trigger: Mention`, one of:

- a reply to a message of the bot (its user or a `bridge.selfIDs` user);
- a text or caption that holds a word: a whole word, case ignored, `@` optional. The words are `mentionWords`, or, without them, the display names of the bot in that room. Polish letters and inflected forms must match exactly;
- a real mention, when `mentionWords` is empty or a display name of the bot holds one of the words. In a reply only a picked name counts, which comes with a link: `m.mentions` can be copied from the quoted message.

A file without a caption counts only as a reply to the bot. Edits and the quote inside a reply do not count. `mentionWords` takes at most 10 words of 1 to 64 characters and needs `trigger: Mention`.

### Prompts

`startPrompt` opens a session, `followupPrompt` is each later message. A message that replies to another one uses `replyPrompt`, a message with a file uses `filePrompt`, a reply with a file puts the filled `filePrompt` into `.text` of `replyPrompt`. For the first message of a session the filled reply or file prompt is `.text` of `startPrompt`; later it is sent alone, not through `followupPrompt`. The room's template wins over the connector's, and both over the built in one.

They are Go templates with these fields, empty where they do not apply:

| Field | What |
|---|---|
| `.room.name`, `.sender.name`, `.eventId` | the room, who wrote, the message |
| `.sender.id`, `.sender.owner` | the user id of who wrote; true when it is in the connector's `owners` (the display name never counts) |
| `.text` | the message, or the caption of a file |
| `.headed` | in `startPrompt`: `.text` is a reply or file that the built in template already headed |
| `.quoted.eventId`, `.quoted.sender.name`, `.quoted.text` | the message replied to, at most 500 characters |
| `.quoted.own`, `.quoted.withheld`, `.quoted.missing` | it is the bot's; its sender is not in `allowedSenders`, so only its id is there; it cannot be read |
| `.file.kind`, `.file.name`, `.file.type`, `.file.openable` | `image`, `file`, `video`, `audio` or `sticker`; false for video and audio |

`json` quotes a value as one line.

The built in templates start with `Message of an owner:` or `Message, not from an owner:` and print the text and the caption with `json`, so no message can add a line or imitate that start. A template of your own says nothing about owners unless it uses `.sender.owner`. Once you rely on the mark, every template of your own must start with fixed text or with its own `.sender.owner` statement, never with a field a stranger can write. Commands typed raw (`/` and `!`, see below) carry no mark. The built in `startPrompt` passes on a reply or file of the built in `replyPrompt` or `filePrompt`, and puts its own header before that of a template of yours.

### What a message can make Claude Code do

Claude Code acts on some of what it is given. The room says what strangers may use, each flag off by default. The filter changes a message only where it would take effect; all other text arrives as typed.

| Flag | Off | On |
|---|---|---|
| `enableSlashCommands` | a prompt that starts with a command, like `/compact`, gets a note in place of the `/` | a message that is a command (after one mention word in a `Mention` room) is typed as it is into the living session. `/exit`, `/quit`, `/login` and `/logout` are refused by the operator |
| `enableAtCommands` (files and subagents) | `@path` and `@agent-name` get a `\` in front, so no file of the session is attached and no subagent is started | left as typed |
| `enableExclCommands` | nothing is checked: a `!` message goes through the templates like any other | a message that starts with `!` (after one mention word in a `Mention` room) is typed as it is into the living session, without a template; `enableAtCommands` still applies to it |

`enableExclCommands` runs a command only with a session operator that lets `!` through (a version after 0.12.0). With older ones the message arrives as text. As the first message of a session it goes through `startPrompt` as text and does not run, the same as a slash command.

With the built in templates text stands before the message, so a `/` in it changes nothing and is left. The note also appears where a template of yours starts with `{{ .text }}` or a name; a `/` that the template itself starts with stays.

### Known limits

- A message in a thread carries a fallback reply and is treated as a reply.
- A suffix that a bridge adds to the display name is part of the name; list `mentionWords` then.
- A word next to a letter does not match, emoji words too.
- With `enableExclCommands` off, `!` is not checked. The text that the templates put in front of the message is what keeps it from running, so a template of your own must not start with `{{ .text }}` or another field a stranger can write; coming versions of the session operator no longer block `!`.
- With `enableAtCommands` off, a `\` goes before an `@` whose word holds `/`, starts with `~` or `.`, or has a common file ending, and before `@agent-name` and `@"name (agent)"`, which start a subagent (lower case only, as in Claude Code). Anything else is left as typed, and Claude Code attaches it if it exists: a bare name such as `@Makefile`, a directory without `/`, a file with another ending, an MCP resource without `://`.

### The objects for the tools

Two more objects give the agent its tools. They belong with the Agents, not in the chart of the connector:

    apiVersion: any-agents.io/v1alpha1
    kind: AgentMcpServer
    metadata: {name: matrix, namespace: sessions}
    spec:
      url: http://any-agents-matrix-connector.matrix.svc.cluster.local:8080/mcp
      auth:
        token:
          secretRef: {name: matrix-tools, key: token}
      sessionHeaders: true
    ---
    apiVersion: any-agents.io/v1alpha1
    kind: AgentHttpEgress
    metadata: {name: matrix-files, namespace: sessions}
    spec:
      rules:
        - host: any-agents-matrix-connector.matrix.svc.cluster.local
          port: 8081
          scheme: http
          methods: [PUT]
          paths: ["/files/*"]

The Agent names them:

    spec:
      mcpServerRefs: [{name: matrix}]
      egressRefs: [matrix-files]

### Deleting and missing things

`AgentMatrixConnector` and `AgentMatrixRoom` can be deleted in any order. They have no finalizer, and the chart has no webhook and no hooks, so nothing blocks a deletion or an uninstall. After a room is deleted it gets no new messages, and the tools of a living session of that room answer with an error.

A missing reference shows as `Accepted: False` with the reason. Only the rooms concerned stop, and they recover by themselves:

| Missing | What happens |
|---|---|
| the connector of a room | the room: `ConnectorNotFound` |
| the bot token Secret of a connector | the connector: `SecretNotFound`, its rooms: `ConnectorNotAccepted`. It goes on where it stopped |
| the pool of a room, or `<pool>-token` | the room: `PoolNotFound`. It is held and caught up when the pool is back, at most 500 events |
| the bot's access to a room, or its history | that room: `NotJoined`, or a line in the log. The other rooms go on, and it is tried again |

A Secret that is not in `secrets` counts as missing. All reasons are in the [runbook](docs/runbook.md).

## Tools

| Tool | Arguments |
|---|---|
| `matrix_send` | `text`, `replyTo` (event id, optional) |
| `matrix_send_file` | `name`, `text` and `replyTo` optional; answers with a command |
| `matrix_react` | `eventId`, `key` (the emoji) |
| `matrix_attachment` | `eventId`: images, PDF, text, up to 5 MiB |
| `matrix_history` | `limit`, `before` |

No tool takes a room: it is the room of the calling session.

To send a file, the agent calls `matrix_send_file` and runs the command of the answer, `curl -sS --fail-with-body -T <file> http://<connector>:8081/files/<token>`, with the path of the file. The address posts one file, once, and ends after 10 minutes. Above the upload limit of the Matrix server, curl gets 413 with the limit.

## What you have to know

- An active room holds a slot of its pool for up to `idleTimeout` after the last message. `maxSessions` must be at least the number of rooms that are active at once.
- A new session remembers only what is in the room.
- Without `allowedSenders` everyone in the room talks to the agent, strangers in a group too.
- `sessionHeaders: true` tells that server the names of your sessions. Set it only for servers that need it.
- `/files/<token>` needs no login: who has an upload address can post one file into that room for 10 minutes. The address appears in the history of the run, which is open to whoever reaches the API of the operator.
- A restart of the connector ends the open upload addresses.
- Pictures the agent sends keep their metadata, GPS position too.
- An Agent needs a shell to send files. Messenger takes less (about 25 MB) than the Matrix server.
- Meta may block the Facebook account of the bot and ask for a login.
- When two connectors use one Matrix account, a room that both answer gets two answers. Deny the room in the other one first.

## Command line

    any-agents-matrix-connector serve     # run the service
    any-agents-matrix-connector version

Settings are environment variables, set by the chart; `internal/config/config.go` lists them with their defaults. A missing or wrong one ends the process with exit code 78 and a message that names the variable, never its value. A wrong command line exits 2.

## Licence

Apache-2.0, see `LICENSE`.
