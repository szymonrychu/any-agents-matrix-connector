# Runbook

Commands for the operator. Placeholders:

| Placeholder | Meaning |
|---|---|
| `<ns>` | namespace of the release |
| `<deploy>` | Deployment of the connector (`kubectl -n <ns> get deploy`) |
| `<room>` | Matrix room id, `!abc:example.com` |
| `<event>` | Matrix event id, `$abc` |
| `<agent>` | kagent agent, `namespace/name` |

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
