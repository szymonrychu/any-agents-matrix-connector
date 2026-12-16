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
| `<cm>` | ConfigMap of the release (`kubectl -n <ns> get cm`), with the plain settings |
| `<image>` | the image of the version in question, `ghcr.io/szymonrychu/kagent-matrix-connector:<version>` |
| `<old-rev>` | helm revision of 0.1.2 (`helm -n <ns> history <release>`) |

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
      --version 0.2.0 -n <ns>
    kubectl get crd matrixconnectors.matrix.szymonrychu.github.io matrixrooms.matrix.szymonrychu.github.io \
      matrixaccessrules.matrix.szymonrychu.github.io
    helm upgrade --install <release> oci://ghcr.io/szymonrychu/charts/kagent-matrix-connector \
      --version 0.2.0 -n <ns> -f values.yaml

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

## Dry run before the upgrade

Runs `config migrate --dry-run` of the new image against the live database and the API server. It sends
every object with `dryRun=All`, so the real validation runs, and writes nothing: no object, no database
row. The running 0.1.2 is not touched. It needs the CRDs (install order above) and a ServiceAccount that may
create the objects, which the new release does not have yet, so use a throwaway one:

    kubectl -n <ns> create serviceaccount kmc-dry-run
    kubectl -n <ns> create role kmc-dry-run --verb=get,list,watch,create,update,patch,delete \
      --resource=matrixconnectors.matrix.szymonrychu.github.io,matrixrooms.matrix.szymonrychu.github.io,matrixaccessrules.matrix.szymonrychu.github.io
    kubectl -n <ns> create rolebinding kmc-dry-run --role=kmc-dry-run --serviceaccount=<ns>:kmc-dry-run
    kubectl -n <ns> apply -f - <<'EOF'
    apiVersion: batch/v1
    kind: Job
    metadata:
      name: kmc-dry-run
    spec:
      backoffLimit: 0
      ttlSecondsAfterFinished: 3600
      template:
        spec:
          restartPolicy: Never
          serviceAccountName: kmc-dry-run
          containers:
            - name: dry-run
              image: <image>
              args: [config, migrate, --dry-run]
              envFrom:
                - configMapRef: {name: <cm>}
              env:
                - {name: CONNECTOR_NAME, value: <release>}
                - name: POD_NAMESPACE
                  valueFrom: {fieldRef: {fieldPath: metadata.namespace}}
                - name: DATABASE_URL
                  valueFrom: {secretKeyRef: {name: connector-db, key: uri}}
                - name: MATRIX_ACCESS_TOKEN
                  valueFrom: {secretKeyRef: {name: matrix, key: token}}
              securityContext:
                runAsNonRoot: true
                readOnlyRootFilesystem: true
                allowPrivilegeEscalation: false
                capabilities: {drop: [ALL]}
                seccompProfile: {type: RuntimeDefault}
    EOF
    kubectl -n <ns> wait --for=condition=complete --timeout=180s job/kmc-dry-run || kubectl -n <ns> logs job/kmc-dry-run
    kubectl -n <ns> logs job/kmc-dry-run

Each line gives kind, object name, action (`create`, `same`, `different`) and field names; values only with
`--show-values` in `args`. Exit code 0 means nothing stops the move; 1 means a difference (an object of that
name already holds other content) or a rule the API server refuses. A difference stops the rollout:
look at the object, then decide. Nothing is ever overwritten.

Clean up afterwards:

    kubectl -n <ns> delete job/kmc-dry-run rolebinding/kmc-dry-run role/kmc-dry-run serviceaccount/kmc-dry-run

## The move

The init container `config-migrate` does it, after `migrate` and while no other process works (the
Deployment is `Recreate`): it creates the objects, keeps the numbers of the rules, reads everything back,
compares every field with the tables and sets the mark in table `config_migration` in the same transaction
that checked the tables. An object that exists with the same content is fine; one with other content stops
it before the mark. A run after the mark ends at once and needs no API server.

    helm upgrade <release> oci://ghcr.io/szymonrychu/charts/kagent-matrix-connector --version 0.2.0 -n <ns> -f values.yaml
    kubectl -n <ns> rollout status deploy/<deploy> --timeout=300s
    kubectl -n <ns> logs deploy/<deploy> -c migrate
    kubectl -n <ns> logs deploy/<deploy> -c config-migrate

While the Deployment restarts, Matrix keeps the messages; the sync fetches them afterwards. If
`config-migrate` fails the pod stays in `Init:Error` and the old pod is already gone (`Recreate`): fix the
cause from the log and the pod retries, or take the way back below.

Do it again on purpose (after fixing an object by hand, or after the way back): run the dry-run Job above
with `args: [config, migrate, --again]` and the ServiceAccount `<deploy>` of the release.

## Compare

    kubectl -n <ns> get mxc,mxr,mxa
    kubectl -n <ns> get mxa -o custom-columns=NAME:.metadata.name,LIST:.spec.list,KIND:.spec.kind,ID:.status.ruleID
    kubectl -n <ns> get mxr -o custom-columns=NAME:.metadata.name,READY:.status.conditions[0].status,REASON:.status.conditions[0].reason

and in the database (`psql "$DATABASE_URL"`, the tables are kept until the owner has accepted):

    SELECT count(*) FROM access_rules;      -- equals the number of mxa objects
    SELECT count(*) FROM room_settings;     -- equals the number of mxr objects
    SELECT id, list, kind FROM access_rules ORDER BY id;   -- ids equal status.ruleID
    SELECT * FROM config_migration;         -- one row: when and with which version

Field by field, as often as you like, with the move's own comparison (exit 0 when every object says `same`):
the dry-run Job above with `args: [config, migrate, --dry-run, --again]` and ServiceAccount `<deploy>`.

## The way back to 0.1.2

Use it on any doubt. The old tables are untouched until the owner has accepted the result, and 0.1.2 reads
them with its own queries. Fields that 0.1.2 does not know (time limits, `description`) are listed as lost in
the output of step 2.

1. Stop the service, so that nobody writes and the advisory lock is free:

       kubectl -n <ns> scale deploy/<deploy> --replicas=0
       kubectl -n <ns> wait --for=delete pod -l app.kubernetes.io/instance=<release> --timeout=120s

2. Write the objects into the old tables, in one transaction, keeping the rule numbers, and remove the mark.
   A Job with the same ServiceAccount, ConfigMap and Secrets as the Deployment, the new image:

       kubectl -n <ns> apply -f - <<'EOF'
       apiVersion: batch/v1
       kind: Job
       metadata:
         name: kmc-export-to-database
       spec:
         backoffLimit: 0
         ttlSecondsAfterFinished: 86400
         template:
           spec:
             restartPolicy: Never
             serviceAccountName: <deploy>
             containers:
               - name: export
                 image: <image>
                 args: [config, export-to-database]
                 envFrom:
                   - configMapRef: {name: <cm>}
                 env:
                   - {name: CONNECTOR_NAME, value: <release>}
                   - name: POD_NAMESPACE
                     valueFrom: {fieldRef: {fieldPath: metadata.namespace}}
                   - name: DATABASE_URL
                     valueFrom: {secretKeyRef: {name: connector-db, key: uri}}
                   - name: MATRIX_ACCESS_TOKEN
                     valueFrom: {secretKeyRef: {name: matrix, key: token}}
                 securityContext:
                   runAsNonRoot: true
                   readOnlyRootFilesystem: true
                   allowPrivilegeEscalation: false
                   capabilities: {drop: [ALL]}
                   seccompProfile: {type: RuntimeDefault}
       EOF
       kubectl -n <ns> wait --for=condition=complete --timeout=180s job/kmc-export-to-database
       kubectl -n <ns> logs job/kmc-export-to-database

   Not complete: read the log, do not go on. The service is still stopped and nothing has changed in the
   tables (one transaction).

3. Save the objects as well (see "Restore the objects"; the pod is gone, so run `kubectl get ... -o yaml`):

       kubectl -n <ns> get mxc,mxr,mxa -o yaml > connector-objects-$(date +%Y%m%d).yaml

4. Roll back to 0.1.2. Helm removes the ServiceAccount, Role and the `MatrixConnector` object of the chart;
   the CRDs and the page's `MatrixRoom` and `MatrixAccessRule` objects stay:

       helm -n <ns> history <release>
       helm -n <ns> rollback <release> <old-rev> --wait --timeout 5m

5. Check: `kubectl -n <ns> rollout status deploy/<deploy>`, `kc room list`, and one message in a test room.
   The page lists the rules and rooms of the tables again, with the same rule numbers.

To go forward again, install 0.2.0 as above; the mark is gone, so the move runs again (dry run first).

## Restore from a database backup

After the old tables are dropped, `config export-to-database` has no tables to fill, and the backup is the way
back to 0.1.2. Do not restore the whole database: that also brings back the sync position and the queues, and
old messages would be handled again. Restore only the four configuration tables, from a `pg_dump -Fc` backup
taken before the drop. No other table has a foreign key to them (checked in migrations 0001 to 0003), so
nothing else is touched.

1. Stop the service: `kubectl -n <ns> scale deploy/<deploy> --replicas=0`.
2. Restore the four tables with their sequence, defaults and constraints (the list picks them from the dump):

       pg_restore -l backup.dump | grep -E ' (access_rules|access_rules_id_seq|room_settings|settings|agent_permissions)( |$)' > tables.toc
       psql "$DATABASE_URL" -c 'DROP TABLE IF EXISTS access_rules, room_settings, settings, agent_permissions'
       pg_restore -d "$DATABASE_URL" -L tables.toc --no-owner backup.dump

   With `-t` alone the table comes back without its id default; the list above keeps the sequence, so new rule
   numbers go on above the old ones. Tried by hand against a temporary Postgres 16.
3. The tables now hold the configuration of the backup. Bring them to the present one with the Job of step 2
   of "The way back to 0.1.2" (`config export-to-database`, the 0.2.0 image, the same ServiceAccount, ConfigMap
   and Secrets).
4. Roll back: `helm -n <ns> rollback <release> <old-rev> --wait --timeout 5m`, and check as in step 5 there.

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
