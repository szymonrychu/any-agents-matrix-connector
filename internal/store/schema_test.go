package store_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store/storetest"
)

// SQLSTATE codes of the constraints.
const (
	uniqueViolation     = "23505"
	checkViolation      = "23514"
	foreignKeyViolation = "23503"
	notNullViolation    = "23502"
)

// schema is every table with its columns in order: name, type, "null" when nullable, and the default after "=".
var schema = map[string][]string{
	"sync_state": {
		"id smallint", "next_batch text null", "filter_id text null", "user_id text null", "device_id text null",
		"last_sync_at timestamptz null", "updated_at timestamptz =now()",
	},
	"rooms": {
		"room_id text", "kind text null", "name text null", "alias text null", "encrypted boolean =false",
		"message_request boolean =false", "membership text", "inviter text null", "member_count integer =0",
		"discovered_at timestamptz =now()", "joined_at timestamptz null", "last_event_at timestamptz null",
		"updated_at timestamptz =now()",
	},
	"room_invites": {"room_id text", "name text"},
	"users": {
		"user_id text", "display_name text null", "facebook_id text null", "first_seen_at timestamptz =now()",
		"last_seen_at timestamptz =now()",
	},
	"room_members": {
		"room_id text", "user_id text", "membership text", "display_name text null", "updated_at timestamptz =now()",
	},
	"access_rules": {
		"id bigint =serial", "list text", "kind text", "value text", "note text null", "preamble text null",
		"created_at timestamptz =now()",
	},
	"room_settings": {
		"room_id text", "agent text null", "trigger text null", "agents_may_initiate boolean =false",
		"agents_may_send_files boolean =false", "anonymize_names boolean =false", "agent_aliases text[] ='{}'::text[]",
		"paused boolean =false", "updated_at timestamptz =now()",
	},
	"settings": {
		"id smallint", "default_agent text null", "preamble text null", "updated_at timestamptz =now()",
	},
	"agent_permissions": {"agent text", "may_request_rooms boolean =false"},
	"inbound": {
		"id bigint =serial", "event_id text", "room_id text", "sender text", "sender_name text null", "body text null",
		"mentioned boolean =false", "origin_ts timestamptz null", "received_at timestamptz =now()", "status text",
		"reason text null", "run_id bigint null", "rule_id bigint null", "media_kind text null", "media_url text null",
		"media_mime text null", "media_size bigint null", "media_name text null", "media_w integer null",
		"media_h integer null", "media_status text null", "media_reason text null", "reply_to_event_id text null",
		"source text ='sync'::text", "edited_at timestamptz null", "redacted boolean =false", "raw jsonb null",
	},
	"runs": {
		"id bigint =serial", "room_id text", "agent text", "kind text", "status text", "reason text null",
		"session_id uuid null", "request_id uuid =gen_random_uuid()", "message_id uuid =gen_random_uuid()",
		"prompt text null", "task_id text null", "accepted_at timestamptz null", "receipt_sent boolean =false",
		"deadline_at timestamptz null", "waiting_since timestamptz null", "started_at timestamptz =now()",
		"finished_at timestamptz null",
	},
	"questions": {
		"id bigint =serial", "run_id bigint", "ask_id text", "kind text", "payload jsonb", "answers jsonb ='[]'::jsonb",
		"next_index integer =0", "status text ='open'::text", "message_id uuid =gen_random_uuid()",
		"posted_at timestamptz null", "answered_at timestamptz null",
	},
	"bindings": {
		"id bigint =serial", "room_id text", "session_id uuid null", "agent text null", "origin text",
		"run_id bigint null", "send_id bigint null", "created_at timestamptz =now()", "released_at timestamptz null",
		"release_reason text null",
	},
	"outbound": {
		"id bigint =serial", "room_id text", "run_id bigint null", "send_id bigint null", "kind text",
		"event_type text ='m.room.message'::text", "body text", "relates_to jsonb null", "file_position smallint null",
		"txn_id text", "event_id text null", "status text", "reason text null", "created_at timestamptz =now()",
		"first_try_at timestamptz null", "sent_at timestamptz null",
	},
	"sends": {
		"id bigint =serial", "session_id uuid", "agent text null", "kind text", "room_id text", "text text null",
		"key text null", "reply_to text null", "ref_event_id text null", "event_id text null", "status text",
		"reason text null", "created_at timestamptz =now()", "claimed_at timestamptz null", "sent_at timestamptz null",
	},
	"send_files": {
		"send_id bigint", "position smallint", "upload_id uuid", "name text", "mime text", "msgtype text", "size bigint",
		"sha256 text", "w integer null", "h integer null", "data bytea null", "content_uri text null",
	},
	"uploads": {
		"id uuid =gen_random_uuid()", "token_sha256 bytea", "session_id uuid", "room_id text", "name text",
		"status text ='open'::text", "mime text null", "size bigint null", "sha256 text null", "w integer null",
		"h integer null", "data bytea null", "created_at timestamptz =now()", "expires_at timestamptz",
	},
	"downloads": {
		"id uuid =gen_random_uuid()", "token_sha256 bytea", "session_id uuid", "room_id text", "name text", "mime text",
		"size bigint", "sha256 text", "data bytea null", "status text ='open'::text", "created_at timestamptz =now()",
		"expires_at timestamptz",
	},
	"attachment_fetches": {
		"id bigint =serial", "room_id text", "inbound_id bigint", "session_id uuid", "created_at timestamptz =now()",
	},
	"history_crawls": {
		"id bigint =serial", "room_id text", "status text", "reason text null", "token text null", "events integer =0",
		"inserted integer =0", "not_before timestamptz null", "created_at timestamptz =now()",
		"updated_at timestamptz =now()", "done_at timestamptz null",
	},
	"access_rule_ids": {"id bigint", "object_uid text", "created_at timestamptz =now()"},
	"alerts": {
		"id bigint =serial", "idem_key text", "body_digest text", "link text", "outbound_id bigint null",
		"created_at timestamptz =now()",
	},
	"config_migration": {"id smallint", "migrated_at timestamptz =now()", "version text"},
	"room_requests": {
		"id bigint =serial", "action text", "target_kind text null", "target text null", "display_name text null",
		"room_id text null", "candidates jsonb null", "session_id uuid null", "agent text null", "status text",
		"reason text null", "created_at timestamptz =now()", "updated_at timestamptz =now()", "decided_by text null",
		"decided_at timestamptz null", "done_at timestamptz null",
	},
	"room_note_sections": {
		"room_id text", "section text", "body text", "version integer", "updated_at timestamptz =now()",
		"updated_by text null",
	},
}

func exec(t *testing.T, db store.DB, sql string, args ...any) {
	t.Helper()
	if _, err := db.Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func scalar[T any](t *testing.T, db store.DB, sql string, args ...any) T {
	t.Helper()
	var v T
	if err := db.QueryRow(t.Context(), sql, args...).Scan(&v); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return v
}

// violates runs sql and wants the given SQLSTATE; constraint "" accepts any constraint.
func violates(t *testing.T, db store.DB, code, constraint, sql string, args ...any) {
	t.Helper()
	_, err := db.Exec(t.Context(), sql, args...)
	var pg *pgconn.PgError
	if !errors.As(err, &pg) || pg.Code != code || (constraint != "" && pg.ConstraintName != constraint) {
		t.Errorf("%s %v: err = %v, want SQLSTATE %s %s", sql, args, err, code, constraint)
	}
}

func TestMigrate_TwiceIsNoop(t *testing.T) {
	ctx, url := t.Context(), storetest.EmptyURL(t)
	if err := store.Migrate(ctx, url); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec(t, db, "UPDATE settings SET default_agent = 'kagent/chat'")
	versions := func() int { return scalar[int](t, db, "SELECT count(*) FROM goose_db_version WHERE version_id > 0") }
	if got := versions(); got != 5 {
		t.Fatalf("%d migrations applied, want 5", got)
	}
	if err := store.Migrate(ctx, url); err != nil {
		t.Fatal(err)
	}
	if got := versions(); got != 5 {
		t.Errorf("%d migrations after the second run, want 5", got)
	}
	if got := scalar[string](t, db, "SELECT default_agent FROM settings"); got != "kagent/chat" {
		t.Errorf("default_agent = %q after the second run", got)
	}
}

func TestMigrate_ConcurrentCallers(t *testing.T) {
	url := storetest.EmptyURL(t)
	if err := store.Migrate(t.Context(), url); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(t.Context(), url)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Back to a schema with everything pending but with goose's own table: every caller sees the
	// same pending migration at once.
	exec(t, db, `DO $$ DECLARE r record; BEGIN
		FOR r IN SELECT tablename FROM pg_tables WHERE schemaname = 'public' AND tablename <> 'goose_db_version' LOOP
			EXECUTE format('DROP TABLE %I CASCADE', r.tablename);
		END LOOP; END $$`)
	exec(t, db, "DELETE FROM goose_db_version WHERE version_id > 0")
	var wg sync.WaitGroup
	errs := make([]error, 3)
	for i := range errs {
		wg.Go(func() { errs[i] = store.Migrate(t.Context(), url) })
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
}

func TestOpen_ErrorHidesPassword(t *testing.T) {
	for _, url := range []string{
		"postgres://u:hunter2@127.0.0.1:1/x",
		"postgres://u:hunter2@127.0.0.1:port/x",
		"postgres://u:hunter2@h/x?sslmode=nope",
		"host=127.0.0.1 password=hunter2 port=nope",
	} {
		_, err := store.Open(t.Context(), url)
		if err == nil || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("Open error = %v", err)
		}
		err = store.Migrate(t.Context(), url)
		if err == nil || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("Migrate error = %v", err)
		}
	}
}

func TestSchema_Columns(t *testing.T) {
	db := storetest.New(t)
	rows, err := db.Query(t.Context(), `
		SELECT c.relname, a.attname || ' ' ||
		       replace(format_type(a.atttypid, a.atttypmod), 'timestamp with time zone', 'timestamptz') ||
		       CASE WHEN a.attnotnull THEN '' ELSE ' null' END ||
		       CASE WHEN pg_get_expr(d.adbin, d.adrelid) LIKE 'nextval(%' THEN ' =serial'
		            ELSE coalesce(' =' || pg_get_expr(d.adbin, d.adrelid), '') END
		FROM pg_class c
		JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
		LEFT JOIN pg_attrdef d ON d.adrelid = c.oid AND d.adnum = a.attnum
		WHERE c.relkind = 'r' AND c.relnamespace = 'public'::regnamespace AND c.relname <> 'goose_db_version'
		ORDER BY c.relname, a.attnum`)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]string{}
	var table, column string
	if _, err := pgx.ForEachRow(rows, []any{&table, &column}, func() error {
		got[table] = append(got[table], column)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for table, want := range schema {
		g, w := slices.Sorted(slices.Values(got[table])), slices.Sorted(slices.Values(want))
		if !slices.Equal(g, w) {
			t.Errorf("%s:\n got %v\nwant %v", table, g, w)
		}
	}
	for table := range got { // also proves that room_holds, attachment_requests and the approval tables are gone
		if schema[table] == nil {
			t.Errorf("unexpected table %s", table)
		}
	}
}

func TestSchema_EveryTableNamesItsWriter(t *testing.T) {
	db := storetest.New(t)
	for table := range schema {
		comment := scalar[sql.NullString](t, db, "SELECT obj_description($1::regclass, 'pg_class')", table).String
		if !strings.HasPrefix(comment, "writer: ") && !strings.HasPrefix(comment, "queue: ") {
			t.Errorf("%s: comment %q", table, comment)
		}
	}
}

func TestSchema_Indexes(t *testing.T) {
	db := storetest.New(t)
	rows, err := db.Query(t.Context(), "SELECT regexp_replace(indexdef, '^CREATE (.*)INDEX \\S+ ON public\\.(\\S+) USING btree ', '\\1\\2 ') FROM pg_indexes WHERE schemaname = 'public'")
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"users (facebook_id)",
		"UNIQUE access_rules (list, kind, value)",
		"UNIQUE access_rule_ids (object_uid)",
		"UNIQUE alerts (idem_key)",
		"UNIQUE alerts (outbound_id)",
		"alerts (created_at)",
		"UNIQUE inbound (event_id)",
		"inbound (room_id, id) WHERE (status = 'new'::text)",
		"inbound (room_id, id)",
		"inbound (room_id, COALESCE(origin_ts, received_at), id)",
		"runs (room_id, id)",
		"runs (session_id, room_id)",
		"UNIQUE runs (room_id) WHERE (status = ANY (ARRAY['starting'::text, 'running'::text, 'waiting'::text]))",
		"UNIQUE runs (request_id)",
		"UNIQUE runs (message_id)",
		"UNIQUE questions (run_id, ask_id)",
		"UNIQUE questions (message_id)",
		"UNIQUE bindings (room_id) WHERE (released_at IS NULL)",
		"UNIQUE bindings (session_id) WHERE ((released_at IS NULL) AND (session_id IS NOT NULL))",
		"UNIQUE outbound (txn_id)",
		"outbound (id) WHERE (status = 'pending'::text)",
		"outbound (room_id, created_at, id)",
		"outbound (event_id) WHERE (event_id IS NOT NULL)",
		"sends (id) WHERE (status = 'queued'::text)",
		"sends (session_id, created_at)",
		"sends (room_id, status)",
		"sends (room_id, created_at, id)",
		"UNIQUE send_files (send_id, \"position\")",
		"UNIQUE uploads (token_sha256)",
		"uploads (expires_at)",
		"UNIQUE downloads (token_sha256)",
		"downloads (expires_at)",
		"attachment_fetches (room_id, created_at)",
		"UNIQUE history_crawls (room_id)",
		"room_requests (id) WHERE (status = ANY (ARRAY['resolving'::text, 'confirmed'::text]))",
		"room_requests (room_id)",
		"room_requests (created_at)",
		"UNIQUE room_note_sections (room_id, section)",
	} {
		if !slices.Contains(got, want) {
			t.Errorf("no index %s", want)
		}
	}
	if t.Failed() {
		t.Logf("indexes:\n%s", strings.Join(got, "\n"))
	}
}

// enums is each column with a fixed set of values and an insert that takes the value as $1 and a unique number as $2.
var enums = []struct {
	column, insert string
	values         []string
}{
	{"rooms.kind", "INSERT INTO rooms (room_id, membership, kind) VALUES ('!r' || $2::int, 'join', $1)", []string{"dm", "group", "matrix", "infrastructure"}},
	{"rooms.membership", "INSERT INTO rooms (room_id, membership) VALUES ('!r' || $2::int, $1)", []string{"invite", "join", "leave"}},
	{"access_rules.list", "INSERT INTO access_rules (list, kind, value) VALUES ($1, 'user', $2::int::text)", []string{"allow", "deny"}},
	{"access_rules.kind", "INSERT INTO access_rules (list, kind, value) VALUES ('deny', $1, $2::int::text)", []string{"user", "facebook", "room", "alias", "display_name"}},
	{"room_settings.trigger", "INSERT INTO room_settings (room_id, trigger) VALUES ('!r' || $2::int, $1)", []string{"all", "mention"}},
	{"inbound.status", "INSERT INTO inbound (event_id, room_id, sender, status) VALUES ('$e' || $2::int, '!r', '@u', $1)", []string{"new", "in-progress", "handled", "ignored", "failed"}},
	{"inbound.media_kind", "INSERT INTO inbound (event_id, room_id, sender, status, media_kind) VALUES ('$e' || $2::int, '!r', '@u', 'new', $1)", []string{"image", "video", "audio", "file", "sticker"}},
	{"inbound.media_status", "INSERT INTO inbound (event_id, room_id, sender, status, media_status) VALUES ('$e' || $2::int, '!r', '@u', 'new', $1)", []string{"attached", "not_attached"}},
	{"inbound.source", "INSERT INTO inbound (event_id, room_id, sender, status, source) VALUES ('$e' || $2::int, '!r', '@u', 'ignored', $1)", []string{"sync", "history"}},
	{"runs.kind", "INSERT INTO runs (room_id, agent, kind, status) VALUES ('!r' || $2::int, 'kagent/chat', $1, 'done')", []string{"first", "follow"}},
	{"runs.status", "INSERT INTO runs (room_id, agent, kind, status) VALUES ('!r' || $2::int, 'kagent/chat', 'first', $1)", []string{"starting", "running", "waiting", "done", "failed"}},
	{"questions.kind", "INSERT INTO questions (run_id, ask_id, kind, payload) VALUES (1, $2::int::text, $1, '{}')", []string{"question", "approval"}},
	{"questions.status", "INSERT INTO questions (run_id, ask_id, kind, payload, status) VALUES (1, $2::int::text, 'question', '{}', $1)", []string{"open", "answered", "closed"}},
	{"bindings.origin", "INSERT INTO bindings (room_id, session_id, origin, run_id, send_id) VALUES ('!r' || $2::int, gen_random_uuid(), $1, 1, 1)", []string{"inbound", "agent"}},
	{"outbound.kind", "INSERT INTO outbound (room_id, kind, body, txn_id, status) VALUES ('!r', $1, 'b', $2::int::text, 'pending')", []string{"error", "question", "agent", "reaction", "notice"}},
	{"outbound.status", "INSERT INTO outbound (room_id, kind, body, txn_id, status) VALUES ('!r', 'agent', 'b', $2::int::text, $1)", []string{"pending", "sent", "failed"}},
	{"sends.kind", "INSERT INTO sends (session_id, kind, room_id, status) SELECT gen_random_uuid(), $1, '!r', 'queued' WHERE $2::int > 0", []string{"message", "reaction"}},
	{"sends.status", "INSERT INTO sends (session_id, kind, room_id, status) SELECT gen_random_uuid(), 'message', '!r', $1 WHERE $2::int > 0", []string{"queued", "sending", "sent", "failed", "refused"}},
	{"send_files.msgtype", "INSERT INTO send_files (send_id, position, upload_id, name, mime, msgtype, size, sha256) VALUES (1, $2::int, gen_random_uuid(), 'a', 'b', $1, 3, 'ab')", []string{"m.image", "m.video", "m.audio", "m.file"}},
	{"uploads.status", "INSERT INTO uploads (token_sha256, session_id, room_id, name, status, expires_at) VALUES (int4send($2::int), gen_random_uuid(), '!r', 'a', $1, now())", []string{"open", "stored", "used"}},
	{"downloads.status", "INSERT INTO downloads (token_sha256, session_id, room_id, name, mime, size, sha256, status, expires_at) VALUES (int4send($2::int), gen_random_uuid(), '!r', 'a', 'b', 1, 'ab', $1, now())", []string{"open", "used"}},
	{"history_crawls.status", "INSERT INTO history_crawls (room_id, status) VALUES ('!r' || $2::int, $1)", []string{"queued", "crawling", "done", "failed"}},
	{"room_requests.action", "INSERT INTO room_requests (action, status) SELECT $1, 'resolving' WHERE $2::int > 0", []string{"open", "invite", "accept"}},
	{"room_requests.target_kind", "INSERT INTO room_requests (action, status, target_kind) SELECT 'open', 'resolving', $1 WHERE $2::int > 0", []string{"matrix", "facebook", "name"}},
	{"room_requests.status", "INSERT INTO room_requests (action, status) SELECT 'open', $1 WHERE $2::int > 0", []string{"resolving", "candidates", "pending_confirmation", "confirmed", "creating", "working", "done", "failed", "rejected"}},
	{"room_note_sections.section", "INSERT INTO room_note_sections (room_id, section, body, version) SELECT '!r', $1, 'b', 1 WHERE $2::int > 0", []string{"preferences", "requests", "work-in-progress", "provided-information", "repeatable-workflows"}},
}

func TestSchema_Enums(t *testing.T) {
	db := storetest.New(t)
	// Parents of the rows with a foreign key; both get id 1.
	exec(t, db, "INSERT INTO runs (room_id, agent, kind, status) VALUES ('!parent', 'kagent/chat', 'first', 'done')")
	exec(t, db, "INSERT INTO sends (session_id, kind, room_id, status) VALUES (gen_random_uuid(), 'message', '!parent', 'sent')")
	n := 0
	for _, e := range enums {
		for _, v := range e.values {
			n++
			if _, err := db.Exec(t.Context(), e.insert, v, n); err != nil {
				t.Errorf("%s = %q: %v", e.column, v, err)
			}
		}
		// The old values of the replaced enums are refused too.
		for _, v := range []string{"bogus", "", "reply", "preset"} {
			n++
			violates(t, db, checkViolation, "", e.insert, v, n)
		}
	}
	violates(t, db, checkViolation, "", "INSERT INTO runs (room_id, agent, kind, status) VALUES ('!x', 'kagent/chat', 'first', 'in-progress')")
	violates(t, db, checkViolation, "", "INSERT INTO runs (room_id, agent, kind, status) VALUES ('!x', 'kagent/chat', 'first', 'handled')")
}

func TestSchema_Checks(t *testing.T) {
	db := storetest.New(t)
	const rule = "INSERT INTO access_rules (list, kind, value) VALUES ($1, $2, $3)"
	violates(t, db, checkViolation, "", rule, "allow", "display_name", "a")
	violates(t, db, checkViolation, "", rule, "deny", "user", "")
	violates(t, db, checkViolation, "", rule, "deny", "user", strings.Repeat("x", 256))
	exec(t, db, rule, "deny", "user", strings.Repeat("x", 255))

	const note = "INSERT INTO room_note_sections (room_id, section, body, version) VALUES ('!r', 'requests', 'b', $1)"
	violates(t, db, checkViolation, "", note, 0)
	exec(t, db, note, 1)

	// The raw event holds the text, so a row without a body may not keep it.
	const inbound = "INSERT INTO inbound (event_id, room_id, sender, status, body, raw) VALUES ($1, '!r', '@u', 'ignored', $2, $3)"
	violates(t, db, checkViolation, "inbound_raw_check", inbound, "$withheld", nil, `{"content":{"body":"x"}}`)
	exec(t, db, inbound, "$withheld", nil, nil)
	exec(t, db, inbound, "$photo", "", `{"content":{}}`)
	violates(t, db, checkViolation, "inbound_raw_check", "UPDATE inbound SET body = NULL WHERE event_id = '$photo'")
	exec(t, db, "UPDATE inbound SET body = NULL, raw = NULL WHERE event_id = '$photo'")

	// A run always has an agent.
	violates(t, db, notNullViolation, "", "INSERT INTO runs (room_id, kind, status) VALUES ('!r', 'follow', 'done')")
}

func TestSchema_UniqueKeys(t *testing.T) {
	db := storetest.New(t)
	twice := func(sql string, args ...any) {
		t.Helper()
		exec(t, db, sql, args...)
		violates(t, db, uniqueViolation, "", sql, args...)
	}
	twice("INSERT INTO access_rules (list, kind, value) VALUES ('deny', 'user', 'a')")
	exec(t, db, "INSERT INTO access_rules (list, kind, value) VALUES ('allow', 'user', 'a')")
	twice("INSERT INTO inbound (event_id, room_id, sender, status) VALUES ('$e', '!r', '@u', 'new')")
	twice("INSERT INTO outbound (room_id, kind, body, txn_id, status) VALUES ('!r', 'agent', 'b', 't', 'pending')")
	twice("INSERT INTO history_crawls (room_id, status) VALUES ('!r', 'queued')")
	twice("INSERT INTO agent_permissions (agent) VALUES ('kagent/chat')")
	twice("INSERT INTO room_note_sections (room_id, section, body, version) VALUES ('!r', 'requests', 'b', 1)")
	twice("INSERT INTO uploads (token_sha256, session_id, room_id, name, expires_at) VALUES ('\\x01', gen_random_uuid(), '!r', 'a', now())")
	twice("INSERT INTO downloads (token_sha256, session_id, room_id, name, mime, size, sha256, expires_at) VALUES ('\\x01', gen_random_uuid(), '!r', 'a', 'b', 1, 'ab', now())")
	id := uuid.New()
	twice("INSERT INTO runs (room_id, agent, kind, status, request_id) VALUES ('!r', 'kagent/chat', 'first', 'done', $1)", id)
	twice("INSERT INTO runs (room_id, agent, kind, status, message_id) VALUES ('!r', 'kagent/chat', 'first', 'done', $1)", id)
	run := scalar[int64](t, db, "SELECT min(id) FROM runs")
	twice("INSERT INTO questions (run_id, ask_id, kind, payload) VALUES ($1, 'ask', 'question', '{}')", run)
	exec(t, db, "INSERT INTO questions (run_id, ask_id, kind, payload, message_id) VALUES ($1, 'ask-2', 'question', '{}', $2)", run, id)
	violates(t, db, uniqueViolation, "", "INSERT INTO questions (run_id, ask_id, kind, payload, message_id) VALUES ($1, 'ask-3', 'question', '{}', $2)", run, id)
}

func TestSchema_SingleRowTables(t *testing.T) {
	db := storetest.New(t)
	for _, table := range []string{"sync_state", "settings"} {
		if got := scalar[[]int](t, db, "SELECT array_agg(id::int) FROM "+table); !slices.Equal(got, []int{1}) {
			t.Errorf("%s ids = %v, want [1]", table, got)
		}
		violates(t, db, checkViolation, "", "INSERT INTO "+table+" (id) VALUES (2)")
		violates(t, db, uniqueViolation, "", "INSERT INTO "+table+" (id) VALUES (1)")
	}
}

func TestSchema_ForeignKeysAndCascades(t *testing.T) {
	db := storetest.New(t)
	count := func(table string) int { return scalar[int](t, db, "SELECT count(*) FROM "+table) }

	const file = "INSERT INTO send_files (send_id, position, upload_id, name, mime, msgtype, size, sha256) VALUES ($1, $2, gen_random_uuid(), 'a.png', 'image/png', 'm.image', 3, 'ab')"
	send := scalar[int64](t, db, "INSERT INTO sends (session_id, kind, room_id, status) VALUES (gen_random_uuid(), 'message', '!r', 'queued') RETURNING id")
	exec(t, db, file, send, 0)
	exec(t, db, file, send, 1)
	violates(t, db, uniqueViolation, "", file, send, 1)
	violates(t, db, foreignKeyViolation, "", file, send+1000, 0)
	exec(t, db, "DELETE FROM sends WHERE id = $1", send)
	if n := count("send_files"); n != 0 {
		t.Errorf("%d files left after their send was deleted", n)
	}

	const question = "INSERT INTO questions (run_id, ask_id, kind, payload) VALUES ($1, 'ask', 'question', '{}')"
	run := newRun(t, db, "!r:example.com", "done", nil)
	exec(t, db, question, run)
	violates(t, db, foreignKeyViolation, "", question, run+1000)
	exec(t, db, "DELETE FROM runs WHERE id = $1", run)
	if n := count("questions"); n != 0 {
		t.Errorf("%d questions left after their run was deleted", n)
	}

	const member = "INSERT INTO room_members (room_id, user_id, membership) VALUES ($1, $2, 'join')"
	for _, room := range []string{"!a", "!b"} {
		exec(t, db, "INSERT INTO rooms (room_id, membership) VALUES ($1, 'join')", room)
	}
	for _, user := range []string{"@x", "@y"} {
		exec(t, db, "INSERT INTO users (user_id) VALUES ($1)", user)
		exec(t, db, member, "!a", user)
		exec(t, db, member, "!b", user)
	}
	violates(t, db, foreignKeyViolation, "", member, "!none", "@x")
	violates(t, db, foreignKeyViolation, "", member, "!a", "@none")
	exec(t, db, "DELETE FROM rooms WHERE room_id = '!a'")
	exec(t, db, "DELETE FROM users WHERE user_id = '@x'")
	if got := scalar[string](t, db, "SELECT string_agg(room_id || user_id, ',') FROM room_members"); got != "!b@y" {
		t.Errorf("members left: %q, want only !b@y", got)
	}
}

// row reads the only row of a table into its struct: every column needs a field and every field a column.
func row[T any](table string) func(context.Context, store.DB) error {
	return func(ctx context.Context, db store.DB) error {
		rows, err := db.Query(ctx, "SELECT * FROM "+table)
		if err != nil {
			return err
		}
		if _, err = pgx.CollectExactlyOneRow(rows, pgx.RowToStructByName[T]); err != nil {
			return fmt.Errorf("%s: %w", table, err)
		}
		return nil
	}
}

// Each table has a struct with exactly its columns, and every nullable column can be read when it is null.
func TestTypes_MatchTables(t *testing.T) {
	db := storetest.New(t)
	tables := map[string]struct {
		insert string
		read   func(context.Context, store.DB) error
	}{
		"sync_state":         {"", row[store.SyncState]("sync_state")},
		"rooms":              {"INSERT INTO rooms (room_id, membership) VALUES ('!r', 'join')", row[store.Room]("rooms")},
		"room_invites":       {"INSERT INTO room_invites (room_id, name) VALUES ('!r', 'n')", row[store.RoomInvite]("room_invites")},
		"users":              {"INSERT INTO users (user_id) VALUES ('@u')", row[store.User]("users")},
		"room_members":       {"INSERT INTO room_members (room_id, user_id, membership) VALUES ('!r', '@u', 'join')", row[store.RoomMember]("room_members")},
		"access_rules":       {"INSERT INTO access_rules (list, kind, value) VALUES ('deny', 'user', 'a')", row[store.AccessRule]("access_rules")},
		"room_settings":      {"INSERT INTO room_settings (room_id) VALUES ('!r')", row[store.RoomSettings]("room_settings")},
		"settings":           {"", row[store.Settings]("settings")},
		"agent_permissions":  {"INSERT INTO agent_permissions (agent) VALUES ('kagent/chat')", row[store.AgentPermissions]("agent_permissions")},
		"inbound":            {"INSERT INTO inbound (event_id, room_id, sender, status) VALUES ('$e', '!r', '@u', 'new')", row[store.Inbound]("inbound")},
		"runs":               {"INSERT INTO runs (room_id, agent, kind, status) VALUES ('!r', 'kagent/chat', 'first', 'starting')", row[store.Run]("runs")},
		"questions":          {"INSERT INTO questions (run_id, ask_id, kind, payload) VALUES (1, 'ask', 'question', '{}')", row[store.Question]("questions")},
		"bindings":           {"INSERT INTO bindings (room_id, origin, run_id) VALUES ('!r', 'inbound', 1)", row[store.Binding]("bindings")},
		"outbound":           {"INSERT INTO outbound (room_id, kind, body, txn_id, status) VALUES ('!r', 'agent', 'b', 't', 'pending')", row[store.Outbound]("outbound")},
		"sends":              {"INSERT INTO sends (session_id, kind, room_id, status) VALUES (gen_random_uuid(), 'message', '!r', 'queued')", row[store.Send]("sends")},
		"send_files":         {"INSERT INTO send_files (send_id, position, upload_id, name, mime, msgtype, size, sha256) VALUES (1, 0, gen_random_uuid(), 'a', 'b', 'm.file', 3, 'ab')", row[store.SendFile]("send_files")},
		"uploads":            {"INSERT INTO uploads (token_sha256, session_id, room_id, name, expires_at) VALUES ('\\x01', gen_random_uuid(), '!r', 'a', now())", row[store.Upload]("uploads")},
		"downloads":          {"INSERT INTO downloads (token_sha256, session_id, room_id, name, mime, size, sha256, expires_at) VALUES ('\\x01', gen_random_uuid(), '!r', 'a', 'b', 1, 'ab', now())", row[store.Download]("downloads")},
		"attachment_fetches": {"INSERT INTO attachment_fetches (room_id, inbound_id, session_id) VALUES ('!r', 1, gen_random_uuid())", row[store.AttachmentFetch]("attachment_fetches")},
		"history_crawls":     {"INSERT INTO history_crawls (room_id, status) VALUES ('!r', 'queued')", row[store.HistoryCrawl]("history_crawls")},
		"access_rule_ids":    {"INSERT INTO access_rule_ids (object_uid) VALUES ('uid')", row[store.AccessRuleID]("access_rule_ids")},
		"alerts":             {"INSERT INTO alerts (idem_key, body_digest, link) VALUES ('key-00000001', 'd', 'https://agents.example.com/a')", row[store.AlertRow]("alerts")},
		"config_migration":   {"INSERT INTO config_migration (id, version) VALUES (1, 'v')", row[store.ConfigMigration]("config_migration")},
		"room_requests":      {"INSERT INTO room_requests (action, status) VALUES ('open', 'resolving')", row[store.RoomRequest]("room_requests")},
		"room_note_sections": {"INSERT INTO room_note_sections (room_id, section, body, version) VALUES ('!r', 'requests', 'b', 1)", row[store.RoomNoteSection]("room_note_sections")},
	}
	// Parents before children.
	order := []string{"rooms", "users", "runs", "sends"}
	for table := range schema {
		if !slices.Contains(order, table) {
			order = append(order, table)
		}
	}
	for _, table := range order {
		tc, ok := tables[table]
		if !ok {
			t.Errorf("%s has no struct", table)
			continue
		}
		if tc.insert != "" {
			exec(t, db, tc.insert)
		}
		if err := tc.read(t.Context(), db); err != nil {
			t.Error(err)
		}
	}
}

// The upgrade from the v0.1.1 schema keeps the rows that are there and leaves rooms as it was.
func TestMigrate_InviteTableOnRowsOfTheOldSchema(t *testing.T) {
	ctx, url := t.Context(), storetest.EmptyURL(t)
	if err := store.Migrate(ctx, url); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec(t, db, "DROP TABLE alerts, room_invites, access_rule_ids, config_migration")
	exec(t, db, "DELETE FROM goose_db_version WHERE version_id IN (2, 3, 4, 5)")
	exec(t, db, "INSERT INTO rooms (room_id, name, membership, inviter) VALUES ('!a', 'Kept', 'invite', '@x:example.com'), ('!b', NULL, 'join', NULL)")
	if err := store.Migrate(ctx, url); err != nil {
		t.Fatal(err)
	}
	if got := scalar[int](t, db, "SELECT count(*) FROM room_invites"); got != 0 {
		t.Errorf("%d claims, want 0", got)
	}
	if got := scalar[string](t, db, "SELECT name FROM rooms WHERE room_id = '!a'"); got != "Kept" {
		t.Errorf("name = %q", got)
	}
	exec(t, db, "INSERT INTO room_invites (room_id, name) VALUES ('!a', 'Claim')")
	exec(t, db, "DELETE FROM rooms WHERE room_id = '!a'")
	if got := scalar[int](t, db, "SELECT count(*) FROM room_invites"); got != 0 {
		t.Errorf("claim stays after its room is deleted: %d", got)
	}
}

func TestCleanInviteName(t *testing.T) {
	for in, want := range map[string]string{
		"  a \t b\n c ": "a b c", "a\x00b": "ab", "x\u202ey\u200bz": "xyz", "\xff\xfeok": "ok", "": "", "\u0000": "",
		strings.Repeat("\u00e9", 150): strings.Repeat("\u00e9", 100),
	} {
		if got := store.CleanInviteName(in); got != want {
			t.Errorf("CleanInviteName(%q) = %q, want %q", in, got, want)
		}
	}
}
