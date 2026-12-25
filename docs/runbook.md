# Runbook

| Placeholder | Meaning |
|---|---|
| `<ns>` | namespace of the release |
| `<objects>` | namespace of the objects (chart value `namespaces`) |

## Where to look

    kubectl -n <objects> get amc,amr
    kubectl -n <objects> describe amr <name>
    kubectl -n <ns> logs deploy/any-agents-matrix-connector

Logs carry ids, sizes and reason codes, never message text, names or tokens. On port 9090, `/readyz` is 200 once the objects are read, and `/metrics` has `amc_sync_last_success_timestamp_seconds{connector}`, `amc_inbound_total{connector,result}` (`posted`, `ignored`, `refused`, `unreadable`) and `amc_sends_total{tool,result}`.

## Status reasons

`Accepted` of a connector or a room:

| Reason | Meaning | What to do |
|---|---|---|
| `InvalidPrompt` | a prompt template does not work | fix `startPrompt`, `followupPrompt`, `replyPrompt` or `filePrompt`; the message names it |
| `SecretNotFound` | the bot token Secret or its key is missing, or may not be read | create it; name it in the chart value `secrets` |
| `ConnectorNotFound` | no connector with the name of `connectorRef` | create it, or fix the name |
| `ConnectorNotAccepted` | the connector of the room has a problem of its own | look at the connector |
| `Duplicate` | an older room object has the same `connectorRef` and `roomID` | delete one |
| `NotJoined` | the bot is not in the room, or joining it failed | invite the bot; it joins by itself. The log says `cannot join the room` |
| `Encrypted` | the room is encrypted, which is not supported | use a room without encryption |
| `PoolNotFound` | the pool or `<pool>-token` is missing, or may not be read | see "Held rooms" |

`Connected` of a connector:

| Reason | Meaning | What to do |
|---|---|---|
| `Unreachable` | the homeserver does not answer, or refuses a request (`error_kind=matrix_refused` in the log) | check `homeserverURL` and the homeserver; it tries again |
| `TokenRefused` | the homeserver refuses the token, or it is another user's than `userID` | see "Refused token" |

## A group message was ignored

It is counted `ignored`. With `trigger: Mention` it has to reply to the bot, hold a word of `mentionWords` (without them: a display name of the bot in that room), or mention the bot for real while the list is empty or a display name holds a listed word. Words match whole and exactly, Polish letters and endings included. A file without a caption counts only as a reply. A new word works from the next message; ignored ones do not come back.

`quoted message not read` in the log: the homeserver did not give the message that a reply answers. The room is read again at the next pass, and its later messages wait. After 5 minutes of failures in that room the replies are posted all the same, saying that the quoted message cannot be read. The wait starts again when the connector restarts, and a room reads at most 500 events back.

## Held rooms

A room with `PoolNotFound` is held: its messages stay in Matrix, the other rooms go on. It is looked at again every 30 seconds, also after a restart.

1. Check that the `SessionPool` of `poolRef` and the Secret `<pool>-token` are in the namespace of the room.
2. Check that the chart value `secrets` names `<pool>-token`.

When the pool answers again, the room catches up with what came after the last message the connector posted or ignored there, at most 500 events. Older ones are left out, and the log says so.

While the operator cannot be reached, no room is held: the messages wait and the log says `operator unavailable`. Check `operator.url` and that the operator admits the connector (`networkPolicy.apiIngressFrom` of the operator).

A message the operator will never take is logged as `message refused, passed over` and counted `refused`. It is not sent again.

## Rooms that cannot be read

`cannot read the history of the room` in the log: the connector missed messages of that room (a restart, a burst, an outage) and the homeserver does not give them. The other rooms go on, the room is tried again at each pass, and nothing of it is posted until its missed messages are. Its status can still be `Accepted: True`. Meanwhile the saved place does not move, so fix the room, or delete its object when it is not wanted.

## Refused token

Get a new token of the same user and put it into the Secret of `accessTokenSecretRef`. The connector reads it within about 30 seconds; no restart is needed.

If another connector uses the same account and device, give it the new token too, and do not log out the old one: `/logout` deletes the device and every token of it.

## Move a room from another connector

Both see the room, so silence the old one first.

1. The `AgentMatrixConnector` is there and `Connected`, the pool is ready.
2. Add the deny rule for the room in the other connector, and wait until its last answer is in the room.
3. Create the `AgentMatrixRoom`. It starts at this moment: a message sent between step 2 and here reaches no one, so send it again.
4. Send a message: exactly one answer.

Back: delete the `AgentMatrixRoom`, then remove the deny rule.

## Restarts and the saved place

The connector keeps its place in the message stream in the account data of the bot, one entry per connector object. The entry holds the place and, for each room, the last message posted or ignored. After a restart it goes on there and reads each room back to that message; a message it had already posted is taken by the operator only once. If the entry is lost, for example after the object got another name, it goes on after the bot's last read message in each room.

It runs as one copy. A restart ends the open upload addresses: ask the agent to call `matrix_send_file` again.
