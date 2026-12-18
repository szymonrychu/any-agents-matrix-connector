# Runbook

Commands for the operator. Placeholders:

| Placeholder | Meaning |
|---|---|
| `<ns>` | namespace of the release |
| `<deploy>` | Deployment of the connector (`kubectl -n <ns> get deploy`) |
| `<room>` | Matrix room id, `!abc:example.com` |
| `<event>` | Matrix event id, `$abc` |
| `<agent>` | kagent agent, `namespace/name` |
| `<release>` | helm release of the connector; it is also the name of the `MatrixConnector` object (`CONNECTOR_NAME`) |
| `<rev-of-0.2.0>`, `<rev-of-0.1.2>` | helm revision of that version (`helm -n <ns> history <release>`) |

The room commands run in the pod, which has every setting of `serve`:

    kc() { kubectl -n <ns> exec -i deploy/<deploy> -c kagent-matrix-connector -- /kagent-matrix-connector "$@"; }
    kc room list

Exit codes: 0 done, 1 failed, 2 wrong command line or unknown room or event (nothing changed), 78 wrong settings.

Only one process works at a time: it holds a Postgres advisory lock. A second one (a rollout that overlaps, a
`serve` started by hand) waits without syncing and is not ready until the first one ends.

## Switch a room from the old connector

Both connectors use one account and see all rooms. First silence the old one, then allow the new one.

1. The new connector runs and knows the room: `kc room list` shows `<room>`. Its messages are stored as
   `ignored` with reason `not_allowed`, and nothing is posted there.
2. Ask the old agent in the room to finish, bring the room notes up to date and start nothing new.
3. In the old connector's database, wait until all three are 0 for the room: runs in progress, waiting
   messages, unsent posts.
4. Add the deny rule for `<room>` in the old connector. Repeat the three counts. Not all 0: remove the rule,
   back to step 3.
5. Note the last message the old connector accepted (its newest handled message of the room): `<event>`.
   Export the room's settings and notes from the old connector as JSON in the shape below and import them:

       kc room import --room <room> --agent <agent> < room.json
       kc room export --room <room>          # the same settings and notes

   The shape: `{"settings": {"trigger": null, "agent_aliases": [], "anonymize_names": false,
   "agents_may_initiate": false, "agents_may_send_files": false}, "notes": [{"section": "preferences",
   "body": "...", "version": 1}]}`. Sections: `preferences`, `requests`, `work-in-progress`,
   `provided-information`, `repeatable-workflows`. The import replaces all notes of the room. A file that is not valid JSON or fails the check (unknown field,
   section, trigger or version) exits 2 and changes nothing.
6. Take the room over after that message:

       kc room take-over --room <room> --after-event <event>

   It allows the room, ends a pause and decides again each message after `<event>` that nobody answered,
   with no limit of waiting messages. It prints `N messages will be answered`; N is the number of messages
   the old connector refused since step 4. An event id that is no message of the room exits 2 and changes
   nothing.
7. Check in the room: one message gets one answer, "seen", a photo, a quote, a reaction.
   `kmc_foreign_posts_total` stays 0.
8. Only after the owner's yes: disable the room in the old connector for good (close its session, remove its
   allow rule, keep its deny rule).

## Roll a room back

1. Pause the room in the new connector and wait for its open run:

       kc room pause --room <room> --wait --show-text

   Waiting messages become `ignored: paused`; new ones are stored and not answered. `--wait` returns when no
   run of the room is open and the room has no agent post still pending in the outbox (a post that Matrix
   did not take yet is sent even after the pause), or fails after `--wait-timeout` (default 10m) naming the
   run that is still open or the outbound rows and sends still pending: a question nobody answers keeps its
   run open for up to 24 h. Run it again, or answer the question first. Do not remove the deny rule of the old
   connector (step 3) before the command has returned without an error.
   The command prints the time and event id of each message nobody will answer (`--show-text` adds the text).
2. Copy the notes back: `kc room export --room <room> > room.json`, and load them into the old connector.
3. Remove the deny rule in the old connector (after step 8 of the switch also add its allow rule back).
4. The old connector does not pick up messages it refused: send the printed messages again in the room.

To go forward again, run `room take-over` with the last message the old connector accepted.

## Rotate the Matrix access token

The token is in two places while both connectors run: the Secret of this connector (in the deploy repo, key
`matrix-access-token` of Secret `<secret>`, SOPS-encrypted) and the Secret of the old connector. A rotation
changes both, or the one left behind ends with exit 1 (`M_UNKNOWN_TOKEN` in its log) and restarts in a loop.

1. Get a new token for the same user and the same device (`MATRIX_DEVICE_ID`): a login with that `device_id`.
   The service refuses a token of another user or device at the start (exit 78 naming `MATRIX_USER_ID` or
   `MATRIX_DEVICE_ID`).
2. Put it into this connector's Secret with the SOPS helper of the deploy repo, deploy, and check:

       kubectl -n <ns> rollout status deploy/<deploy>
       kubectl -n <ns> logs deploy/<deploy> | grep -c M_UNKNOWN_TOKEN     # 0

   and that `kmc_sync_last_success_timestamp_seconds` moves.
3. Put the same token into the old connector's Secret and restart it.
4. Retire the old token only after both run on the new one. Do not log it out with `/logout` if it belongs to
   the same device: that deletes the device and every token of it, the new one too.

The token never appears in logs, errors or metrics; a log line names only the Matrix error code.

## Stuck outbox

Signs: `kmc_outbound_oldest_pending_seconds` grows, or `kmc_outbound_unclear_total` rises, or agents' sends
stay queued. The outbox posts each row once, in order per room, and retries Synapse errors; a row it cannot
place after a lost answer ends `failed` (unclear) after about 2 h.

1. Is the process working? `/readyz` on port 9090 is 200, and `kc room list` answers. A refused token ends the
   process (see the rotation above).
2. Look at the oldest rows (in the database pod of the connector, `psql "$DATABASE_URL"`):

       SELECT id, room_id, kind, status, created_at, first_try_at FROM outbound
        WHERE status = 'pending' ORDER BY id LIMIT 20;
       SELECT id, room_id, kind, status, created_at FROM sends
        WHERE status IN ('queued', 'sending') ORDER BY id LIMIT 20;

3. Read the log of the room: `kubectl -n <ns> logs deploy/<deploy> | grep '<room>'`. A room the bot left, or
   that refuses posts, holds only its own rows; the others keep moving.
4. Last resort, after the cause is gone or for a row that must not be posted any more: pause the room
   (`kc room pause --room <room>`), then end that row by hand:

       UPDATE outbound SET status = 'failed', reason = 'operator' WHERE id = <id> AND status = 'pending';

   Then end the pause with `kc room take-over --room <room> --after-event <event>`, where `<event>` is the last
   message that was answered: the messages after it are decided again and answered.

# Operator: configuration in cluster objects (0.2.0 and later)

Rooms, rules, defaults, limits and agent rights are the objects `MatrixRoom` (`mxr`), `MatrixAccessRule`
(`mxa`) and `MatrixConnector` (`mxc`, one, named like the release). The page and `kc room ...` change them;
`connector.spec` of the chart is the `MatrixConnector` object, and what helm writes belongs to git and
cannot be changed on the page (pausing a room and adding a deny rule always work). Messages, notes, names
and requests stay in Postgres.

The pod's ServiceAccount has one Role in the namespace of the release: the three kinds, their status and
`events.k8s.io` events. No Secrets, no ClusterRole.

Examples below use `<release>=kagent-matrix-connector`, `<ns>=kagent`.

## Install order

The CRD chart is a release of its own and goes first. Helm never updates or deletes a chart's CRDs by itself
and a chart cannot create a kind and an object of it in one install. The CRDs carry
`helm.sh/resource-policy: keep`, so removing the CRD release leaves them in the cluster.

    helm upgrade --install kagent-matrix-connector-crds oci://ghcr.io/szymonrychu/charts/kagent-matrix-connector-crds \
      --version 0.3.0 -n <ns>
    kubectl get crd matrixconnectors.matrix.szymonrychu.github.io matrixrooms.matrix.szymonrychu.github.io \
      matrixaccessrules.matrix.szymonrychu.github.io
    helm upgrade --install <release> oci://ghcr.io/szymonrychu/charts/kagent-matrix-connector \
      --version 0.3.0 -n <ns> -f values.yaml

A new CRD version comes with a new CRD chart version: upgrade it first, the same command. Never delete a CRD
by hand: that deletes every object of its kind. Export first (see "Restore the objects").

Minimal `values.yaml` (the moved settings are refused with the name of the new field):

    databaseUrl: {secretName: connector-db, key: uri}
    secretEnv:
      MATRIX_ACCESS_TOKEN: {secretName: matrix, key: token}
    env:
      MATRIX_HOMESERVER_URL: https://matrix.example.com
      MATRIX_USER_ID: "@bot:example.com"
      KAGENT_URL: http://kagent.example.com:8083
      KAGENT_OWNER_ISSUER: https://sso.example.com/realms/example
      KAGENT_OWNER_SUBJECT: owner-subject
      TOOLS_PUBLIC_URL: http://connector.example.com:8080
      PAGE_PUBLIC_URL: https://kagent.example.com/matrix/
      PAGE_OIDC_ISSUER: https://sso.example.com/realms/example
    connector:
      spec:
        turns: {runTimeout: 30m}
        agents:
          - {namespace: kagent, name: assistant, runTimeout: 4h, mayRequestRooms: true}

Optional: `api.enabled: true` with `env.API_CALLERS` and `env.API_ALERT_LINK_PREFIX` opens port 8082;
`networkPolicy.enabled: true` needs the two lists described in the README (egress and ingress), or the pod
loses the database, the homeserver, kagent and DNS.

## Upgrade

From 0.1.2 go through 0.2.0 first: 0.2.0 moves the configuration of the database tables into the cluster
objects, and 0.3.0 drops the tables. A 0.3.0 migration that finds settings in the tables and no mark of the
move stops with "install 0.2.0 first" and drops nothing; install 0.2.0, let its `config-migrate` finish
(`kubectl -n <ns> logs deploy/<deploy> -c config-migrate`), then install 0.3.0. Empty tables without a mark
(a fresh install) are dropped without a word. The tables `access_rule_ids` and `config_migration` stay.

Before 0.3.0, make a backup and prove it. A backup that was never restored is a hope:

    pg_dump -Fc "$DATABASE_URL" -f kmc-before-0.3.0.dump
    createdb kmc_restore_check
    pg_restore -d kmc_restore_check --no-owner kmc-before-0.3.0.dump
    psql kmc_restore_check -c 'SELECT count(*) FROM inbound' -c 'SELECT count(*) FROM access_rules'
    dropdb kmc_restore_check

The counts must match the live database. Restore only into a throwaway database. Keep the dump until 0.3.0 has run for as long as you want a way back.

Then upgrade the CRD chart and the release (install order above, `--version 0.3.0`). The pod no longer has an
init container for the move.

## The way back after 0.3.0

Migration 0006 has no way down. The four tables are gone, and the backup is the only copy of them.

**To 0.2.0: `helm rollback` only, no restore, nothing lost.** 0.2.0 reads its settings from the cluster
objects and never queries the four tables outside the move. Checked with the v0.2.0 code: its `migrate`
accepts a database at schema 6 and changes nothing, its start check skips missing tables, `config migrate`
ends at once on the mark, and its end-to-end tests pass on such a database.

    helm -n <ns> rollback <release> <rev-of-0.2.0> --wait --timeout 5m

**To 0.1.2: only with the backup.** 0.1.2 reads the four tables, so they must come back. Use the dump made
before 0.3.0: it holds the tables as they were at the move to 0.2.0. Every change of a rule, a room, the
default agent or an agent right since then exists only in the objects (0.2.0 and 0.3.0 write nowhere else),
so 0.1.2 starts without it, and it knows nothing of the objects or of the fields that only they hold (time
limits, `description`). Write down the objects first (`kc config export > connector-objects.yaml`) and apply
the changes by hand afterwards. 0.1.2 accepts a database whose migrations it does not know (proven for
schema 4; schema 5 and 6 rows were not tried with the 0.1.2 binary).

1. Stop the connector: `kubectl -n <ns> scale deploy/<deploy> --replicas=0`, and wait until the pod is gone.
2. Restore: `pg_restore -d "$DATABASE_URL" --clean --if-exists --no-owner kmc-before-0.3.0.dump`.
3. `helm -n <ns> rollback <release> <rev-of-0.1.2> --wait --timeout 5m`.

**Every restore loses what was written after the backup** (messages, queues, notes, requests, bindings) and
sets the sync position back. The connector then fetches the messages of that time again, and because their
event ids are kept only in the database (`inbound.event_id`), the ones that were already answered are new to
it and may be answered a second time. To avoid that, pause every room before the restored database is used:
for 0.2.0 set `spec.paused: true` on every `MatrixRoom` (the objects are not in the dump, so the pause
survives), start, wait until the sync has caught up (`kmc_sync_last_success_timestamp_seconds` moves, the
page shows the old messages as paused), then set `paused: false`. Do not use `room take-over` for that: it
decides the kept messages again. For 0.1.2 the pause is the column `paused` of `room_settings`
(`UPDATE room_settings SET paused = true` after the restore, before the scale-up); a room without a row there
is not covered, and this path was not tried.

Pods and Jobs that you run by hand from the image need `runAsUser: 65532` and `runAsGroup: 65532`: the image's
user is the name `nonroot`, which Kubernetes cannot check against `runAsNonRoot` without a number. A private
registry needs the same `imagePullSecrets` as the release (`spec.imagePullSecrets`, a list of `{name: ...}`);
the chart's own pod gets them from `imagePullSecrets` in the values.

    securityContext:
      runAsNonRoot: true
      runAsUser: 65532
      runAsGroup: 65532
      readOnlyRootFilesystem: true
      allowPrivilegeEscalation: false
      capabilities: {drop: [ALL]}
      seccompProfile: {type: RuntimeDefault}

## Restore the objects

Back up regularly and before a CRD or namespace deletion. Configuration is no longer in the database backup.

    kc config export > connector-objects-$(date +%Y%m%d).yaml

The file holds all objects as YAML without status and server fields. Restore into an empty or damaged
namespace (CRDs installed first):

    kubectl -n <ns> create -f connector-objects-<date>.yaml

First remove the `MatrixConnector` document from the file: helm owns it, and `helm upgrade` brings it back.
Do not use `kubectl apply --server-side`: it makes the field manager an owner of every field, and the page
would refuse each change as "set in git". The connector writes the status again on its own. A rule that is created again is a new object and gets a
new number: the old number stays in the message history and names nothing.

## Conditions

Read them with `kubectl -n <ns> describe mxr <name>`, or `kubectl -n <ns> get mxr,mxc,mxa`. The messages
never hold names or texts. Events on a room: `TurnTimedOut`, `TurnFailed`, `AgentMissing`, `AccessDenied`,
`Paused`, `Resumed`.

| Object, condition | Reason | What it means, what to do |
|---|---|---|
| `MatrixConnector` `Ready` | `Ready` | Works |
| | `ConfigInvalid` | A value passed the schema but cannot be used; see `ConfigValid`, fix the object (or `connector.spec`) |
| | `MatrixUnavailable` | No good sync; see `MatrixConnected`, the homeserver, the token (rotation section) |
| | `KagentUnavailable` | kagent does not answer; see `KagentReachable` |
| | `NotUsed` | This object is not the one named like the release (`CONNECTOR_NAME`); delete it or rename the release |
| `MatrixConnector` `ConfigValid` | `PreambleInvalid` | The preamble template does not render; the built-in one is used. Fix `spec.preamble` |
| | `LimitsInvalid` | A limit is out of range for the connector; the built-in one is used. Fix the field named in the message |
| `MatrixConnector` `MatrixConnected` | `SyncStale` | No good sync for longer than the limit of readiness. Check `kmc_sync_last_success_timestamp_seconds`, the homeserver and the token |
| `MatrixConnector` `KagentReachable` | `Unavailable` | `KAGENT_URL` does not answer. Check kagent and the NetworkPolicy; messages wait |
| `MatrixConnector` `BridgeConnected` | `Unavailable` | The bridge provisioning API does not answer |
| | `NotConfigured` | `MATRIX_BRIDGE_PROVISIONING_URL` is not set; fine if you have no bridge |
| `MatrixRoom` `Ready` | `Ready` | Messages are answered |
| | `Paused` | `spec.paused: true`; messages are kept, none is answered. `kc room take-over` or set it false |
| | `NoAgent` | No `agentRef` and no `defaultAgent`. Set one |
| | `AgentNotReady` | The agent exists but is not ready in kagent. Look at the agent |
| | `KagentUnavailable` (Unknown) | kagent does not answer, so it is not known whether the agent is ready; see `KagentReachable` |
| | `AccessDenied` | A deny rule matches, or no allow rule and `defaultPolicy: Deny`. See `AccessAllowed` |
| | `NotJoined` | The bot has not joined (an invite waits, or it left). Accept on the page |
| | `RoomUnknown` | The bot does not know this `roomID` (typo, or it never was in it) |
| | `Encrypted` | End-to-end encrypted room; not supported |
| | `Infrastructure` | A room of the bridge; never answered |
| | `Duplicate` | Another, older object has the same `roomID`; delete this one |
| `MatrixRoom` `AccessAllowed` | `RuleDenies` | The message names the rule object; delete or change it |
| | `NoRule` | No rule lets the sender in. Add an allow rule or change `defaultPolicy` |
| `MatrixRoom` `AgentReady` | `AgentMissing` | The agent named does not exist in kagent. Fix `agentRef` |
| | `AgentNotReady` | Exists, not ready |
| | `NoAgent` | See `Ready` `NoAgent` |
| | `KagentUnavailable` (Unknown) | kagent does not answer; status is not known |
| `MatrixRoom` `LastTurnSucceeded` | `TimedOut` | Stopped at the time limit (`status.effective.runTimeout`); raise `spec.runTimeout` of the room or agent |
| | `Cancelled` | Stopped by a person or a restart |
| | `TurnFailed` | The agent or kagent failed the turn; see the agent's log |
| | `Rejected` | kagent refused the turn |
| | `SessionGone`, `SessionLocked` | The kagent session vanished or is busy; the next message starts a new one |
| | `QuestionExpired` | A question to the person was not answered in time |
| | `Other` | None of these; see the connector log (ids and codes only) |
| | `NoTurnYet` (Unknown) | No turn since the object exists |
| `MatrixAccessRule` `Ready` | `Active` | In use |
| | `Duplicate` | An older object has the same list, kind and value; delete this one |
| | `PreambleInvalid` | The rule works, its preamble does not render and is not used. Fix `spec.preamble` |

The API server away: the connector goes on with the last snapshot, the page shows everything and saves
nothing (503 "Not saved"), and `kmc_config_age_seconds` grows. At start it waits, not ready, until the API
server answers; Matrix keeps the messages.
