package store_test

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store/storetest"
)

const room = "!a:example.com"

func newRun(t *testing.T, db store.DB, roomID, status string, session *uuid.UUID) int64 {
	t.Helper()
	return scalar[int64](t, db, "INSERT INTO runs (room_id, agent, kind, status, session_id) VALUES ($1, 'kagent/chat', 'first', $2, $3) RETURNING id",
		roomID, status, session)
}

func inTx(t *testing.T, db *pgxpool.Pool, f func(pgx.Tx) error) {
	t.Helper()
	if err := store.InTx(t.Context(), db, f); err != nil {
		t.Fatal(err)
	}
}

func TestInTx(t *testing.T) {
	db := storetest.New(t)
	insert := func(roomID string) func(pgx.Tx) error {
		return func(tx pgx.Tx) error {
			_, err := tx.Exec(t.Context(), "INSERT INTO rooms (room_id, membership) VALUES ($1, 'join')", roomID)
			return err
		}
	}
	inTx(t, db, insert("!kept"))
	boom := errors.New("boom")
	if err := store.InTx(t.Context(), db, func(tx pgx.Tx) error {
		if err := insert("!lost")(tx); err != nil {
			return err
		}
		return boom
	}); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want boom", err)
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Error("the panic was swallowed")
			}
		}()
		_ = store.InTx(t.Context(), db, func(tx pgx.Tx) error {
			_ = insert("!panicked")(tx)
			panic("boom")
		})
	}()
	if got := scalar[string](t, db, "SELECT string_agg(room_id, ',') FROM rooms"); got != "!kept" {
		t.Errorf("rows %q, want only !kept", got)
	}
}

func TestLocks_HeldUntilTransactionEnds(t *testing.T) {
	ctx, db := t.Context(), storetest.New(t)
	session := uuid.New()
	locks := map[string]func(pgx.Tx) error{
		"room":          func(tx pgx.Tx) error { return store.LockRoom(ctx, tx, room) },
		"other room":    func(tx pgx.Tx) error { return store.LockRoom(ctx, tx, "!b:example.com") },
		"session":       func(tx pgx.Tx) error { return store.LockSession(ctx, tx, session) },
		"other session": func(tx pgx.Tx) error { return store.LockSession(ctx, tx, uuid.New()) },
		// A room id that equals a session id is still another lock.
		"room named like the session": func(tx pgx.Tx) error { return store.LockRoom(ctx, tx, session.String()) },
	}
	// try takes the lock in a transaction of its own and tells whether it was free.
	try := func(lock func(pgx.Tx) error) bool {
		err := store.InTx(ctx, db, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '100ms'"); err != nil {
				return err
			}
			return lock(tx)
		})
		return err == nil
	}
	inTx(t, db, func(tx pgx.Tx) error {
		if err := errors.Join(locks["session"](tx), locks["room"](tx), locks["room"](tx)); err != nil {
			return err
		}
		for name, lock := range locks {
			if free, want := try(lock), name != "room" && name != "session"; free != want {
				t.Errorf("%s: free = %v, want %v", name, free, want)
			}
		}
		return nil
	})
	for name, lock := range locks {
		if !try(lock) {
			t.Errorf("%s is still held after the commit", name)
		}
	}
}

func TestInboundByID(t *testing.T) {
	ctx, db := t.Context(), storetest.New(t)
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	id := scalar[int64](t, db, `
		INSERT INTO inbound (event_id, room_id, sender, sender_name, body, mentioned, origin_ts, received_at, status,
			reason, run_id, rule_id, media_kind, media_url, media_mime, media_size, media_name, media_w, media_h,
			media_status, media_reason, reply_to_event_id, source, edited_at, redacted, raw)
		VALUES ('$e', $1, '@u:example.com', 'U', 'hi', true, $2, $2, 'handled', 'r', 7, 8, 'image', 'mxc://example.com/a',
			'image/png', 9, 'a.png', 10, 11, 'attached', 'mr', '$q', 'history', $2, true, '{"a": 1}')
		RETURNING id`, room, at)
	got, err := store.InboundByID(ctx, db, id)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []*time.Time{got.OriginTS, &got.ReceivedAt, got.EditedAt} {
		if p == nil || !p.Equal(at) {
			t.Fatalf("time %v, want %v", p, at)
		}
		*p = at
	}
	want := store.Inbound{
		ID: id, EventID: "$e", RoomID: room, Sender: "@u:example.com", SenderName: new("U"), Body: new("hi"),
		Mentioned: true, OriginTS: &at, ReceivedAt: at, Status: "handled", Reason: new("r"), RunID: new(int64(7)),
		RuleID: new(int64(8)), MediaKind: new("image"), MediaURL: new("mxc://example.com/a"), MediaMime: new("image/png"),
		MediaSize: new(int64(9)), MediaName: new("a.png"), MediaW: new(10), MediaH: new(11), MediaStatus: new("attached"),
		MediaReason: new("mr"), ReplyToEventID: new("$q"), Source: "history", EditedAt: &at, Redacted: true,
		Raw: json.RawMessage(`{"a": 1}`),
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
	if _, err := store.InboundByID(ctx, db, id+1); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("unknown id: err = %v, want pgx.ErrNoRows", err)
	}
}

func TestOneOpenRunPerRoom(t *testing.T) {
	db := storetest.New(t)
	const insert = "INSERT INTO runs (room_id, agent, kind, status) VALUES ($1, 'kagent/chat', 'follow', $2)"
	first := newRun(t, db, room, "starting", nil)
	for _, held := range []string{"starting", "running", "waiting"} {
		exec(t, db, "UPDATE runs SET status = $1 WHERE id = $2", held, first)
		for _, status := range []string{"starting", "running", "waiting"} {
			violates(t, db, uniqueViolation, "runs_open_room_idx", insert, room, status)
		}
	}
	exec(t, db, insert, "!b:example.com", "starting")
	exec(t, db, "UPDATE runs SET status = 'done' WHERE id = $1", first)
	exec(t, db, insert, room, "starting")
}

func TestOpenRun(t *testing.T) {
	ctx, db := t.Context(), storetest.New(t)
	newRun(t, db, "!b:example.com", "running", nil)
	newRun(t, db, room, "failed", nil)
	open := func() *store.Run {
		t.Helper()
		run, err := store.OpenRun(ctx, db, room)
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
	if run := open(); run != nil {
		t.Fatalf("OpenRun = %+v without an open run", run)
	}
	id := newRun(t, db, room, "starting", nil)
	for _, status := range []string{"starting", "running", "waiting"} {
		exec(t, db, "UPDATE runs SET status = $1 WHERE id = $2", status, id)
		if run := open(); run == nil || run.ID != id || run.Status != status || run.Agent != "kagent/chat" {
			t.Fatalf("OpenRun = %+v, want run %d %s", run, id, status)
		}
	}
	exec(t, db, "UPDATE runs SET status = 'done' WHERE id = $1", id)
	if run := open(); run != nil {
		t.Fatalf("OpenRun = %+v after the run is done", run)
	}
}

func TestNewestRunForSession(t *testing.T) {
	ctx, db := t.Context(), storetest.New(t)
	session, other := uuid.New(), uuid.New()
	newest := func(s uuid.UUID, roomID string) *store.Run {
		t.Helper()
		run, err := store.NewestRunForSession(ctx, db, s, roomID)
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
	for _, reason := range []string{"timeout", "cancelled"} {
		newRun(t, db, room, "done", &session)
		id := newRun(t, db, room, "failed", &session)
		exec(t, db, "UPDATE runs SET reason = $1 WHERE id = $2", reason, id)
		newRun(t, db, room, "done", &other)
		newRun(t, db, "!b:example.com", "done", &session)
		run := newest(session, room)
		if run == nil || run.ID != id || run.Status != "failed" || run.Reason == nil || *run.Reason != reason ||
			run.SessionID == nil || *run.SessionID != session {
			t.Fatalf("newest run = %+v, want run %d with reason %s", run, id, reason)
		}
	}
	if run := newest(session, "!c:example.com"); run != nil {
		t.Errorf("another room: %+v", run)
	}
	if run := newest(uuid.New(), room); run != nil {
		t.Errorf("another session: %+v", run)
	}
}

// outboundRow is what AddOutbound decides about a row.
type outboundRow struct {
	TxnID, Kind, EventType, Body, Status string
	RunID, SendID                        *int64
	FilePosition                         *int
	RelatesTo                            json.RawMessage
}

func outboundRows(t *testing.T, db store.DB, ids []int64) []outboundRow {
	t.Helper()
	rows, err := db.Query(t.Context(), `SELECT txn_id, kind, event_type, body, status, run_id, send_id, file_position, relates_to
		FROM unnest($1::bigint[]) WITH ORDINALITY i(id, n) JOIN outbound USING (id) WHERE room_id = $2 ORDER BY n`, ids, room)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowToStructByName[outboundRow])
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestAddOutbound_FixedTxnIDs(t *testing.T) {
	ctx, db := t.Context(), storetest.New(t)
	add := func(tx pgx.Tx) ([]int64, error) {
		return store.AddOutbound(ctx, tx, store.NewOutbound{RoomID: room, Kind: "agent", SendID: 34, Chunks: []string{"a", "b"}})
	}
	var ids []int64
	inTx(t, db, func(tx pgx.Tx) (err error) { ids, err = add(tx); return err })
	rows := outboundRows(t, db, ids)
	if len(rows) != 2 || rows[0].TxnID != "kmc-s34-0" || rows[0].Body != "a" || rows[1].TxnID != "kmc-s34-1" || rows[1].Body != "b" {
		t.Fatalf("rows = %+v", rows)
	}
	err := store.InTx(ctx, db, func(tx pgx.Tx) error { _, err := add(tx); return err })
	var pg *pgconn.PgError
	if !errors.As(err, &pg) || pg.Code != uniqueViolation || pg.ConstraintName != "outbound_txn_id_key" {
		t.Errorf("second call: err = %v, want a violation of outbound_txn_id_key", err)
	}
	if n := scalar[int](t, db, "SELECT count(*) FROM outbound"); n != 2 {
		t.Errorf("%d rows after the second call, want 2", n)
	}
}

func TestAddOutbound_Kinds(t *testing.T) {
	ctx, db := t.Context(), storetest.New(t)
	reply := json.RawMessage(`{"m.in_reply_to": {"event_id": "$e"}}`)
	react := json.RawMessage(`{"key": "+1", "event_id": "$e", "rel_type": "m.annotation"}`)
	const message = "m.room.message"
	for _, tc := range []struct {
		name string
		in   store.NewOutbound
		want []outboundRow
	}{
		{"error of a run", store.NewOutbound{Kind: "error", RunID: 5, Chunks: []string{"sorry"}},
			[]outboundRow{{TxnID: "kmc-r5-error-0", Kind: "error", EventType: message, Body: "sorry", RunID: new(int64(5))}}},
		{"second question in two chunks", store.NewOutbound{Kind: "question", RunID: 5, QuestionID: 9, QuestionIndex: 1, Chunks: []string{"q", "r"}},
			[]outboundRow{
				{TxnID: "kmc-q9-1-0", Kind: "question", EventType: message, Body: "q", RunID: new(int64(5))},
				{TxnID: "kmc-q9-1-1", Kind: "question", EventType: message, Body: "r", RunID: new(int64(5))},
			}},
		{"text and files, the relation on the first row only", store.NewOutbound{Kind: "agent", SendID: 7, Chunks: []string{"t"}, RelatesTo: reply,
			Files: []store.SendFile{{SendID: 7, Position: 0, Name: "a.png"}, {SendID: 7, Position: 1, Name: "b.pdf"}}},
			[]outboundRow{
				{TxnID: "kmc-s7-0", Kind: "agent", EventType: message, Body: "t", SendID: new(int64(7)), RelatesTo: reply},
				{TxnID: "kmc-s7-1", Kind: "agent", EventType: message, Body: "a.png", SendID: new(int64(7)), FilePosition: new(0)},
				{TxnID: "kmc-s7-2", Kind: "agent", EventType: message, Body: "b.pdf", SendID: new(int64(7)), FilePosition: new(1)},
			}},
		{"files only", store.NewOutbound{Kind: "agent", SendID: 8, RelatesTo: reply, Files: []store.SendFile{{SendID: 8, Name: "c.png"}}},
			[]outboundRow{{TxnID: "kmc-s8-0", Kind: "agent", EventType: message, Body: "c.png", SendID: new(int64(8)), FilePosition: new(0), RelatesTo: reply}}},
		{"reaction", store.NewOutbound{Kind: "reaction", EventType: "m.reaction", SendID: 9, Chunks: []string{"+1"}, RelatesTo: react},
			[]outboundRow{{TxnID: "kmc-s9-0", Kind: "reaction", EventType: "m.reaction", Body: "+1", SendID: new(int64(9)), RelatesTo: react}}},
		{"notice of a request", store.NewOutbound{Kind: "notice", RequestID: 3, Chunks: []string{"waiting"}},
			[]outboundRow{{TxnID: "kmc-d3-0", Kind: "notice", EventType: message, Body: "waiting"}}},
		{"second event of a request", store.NewOutbound{Kind: "notice", EventType: "com.example.accept", RequestID: 3, FirstN: 1, Chunks: []string{""}},
			[]outboundRow{{TxnID: "kmc-d3-1", Kind: "notice", EventType: "com.example.accept"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.in.RoomID = room
			var ids []int64
			inTx(t, db, func(tx pgx.Tx) (err error) { ids, err = store.AddOutbound(ctx, tx, tc.in); return err })
			for i := range tc.want {
				tc.want[i].Status = "pending"
			}
			if got := outboundRows(t, db, ids); len(ids) != len(tc.want) || !equalJSON(t, got, tc.want) {
				t.Errorf("ids %v\n got %+v\nwant %+v", ids, got, tc.want)
			}
		})
	}
}

// equalJSON compares by value, so pointers and the spacing of jsonb do not matter.
func equalJSON(t *testing.T, a, b any) bool {
	t.Helper()
	x, errX := json.Marshal(a)
	y, errY := json.Marshal(b)
	if err := errors.Join(errX, errY); err != nil {
		t.Fatal(err)
	}
	var u, v any
	if err := errors.Join(json.Unmarshal(x, &u), json.Unmarshal(y, &v)); err != nil {
		t.Fatal(err)
	}
	return reflect.DeepEqual(u, v)
}

func TestAddOutbound_WrongInputAddsNothing(t *testing.T) {
	ctx, db := t.Context(), storetest.New(t)
	one := []string{"a"}
	file := []store.SendFile{{Name: "a.png"}}
	for name, in := range map[string]store.NewOutbound{
		"unknown kind":             {Kind: "reply", RunID: 1, Chunks: one},
		"error without a run":      {Kind: "error", SendID: 1, Chunks: one},
		"error of two chunks":      {Kind: "error", RunID: 1, Chunks: []string{"a", "b"}},
		"question without its id":  {Kind: "question", RunID: 1, Chunks: one},
		"question without its run": {Kind: "question", QuestionID: 1, Chunks: one},
		"agent without a send":     {Kind: "agent", RunID: 1, Chunks: one},
		"agent with a run":         {Kind: "agent", SendID: 1, RunID: 1, Chunks: one},
		"reaction of two chunks":   {Kind: "reaction", SendID: 1, Chunks: []string{"a", "b"}},
		"reaction with a file":     {Kind: "reaction", SendID: 1, Files: file},
		"notice without a request": {Kind: "notice", RunID: 1, Chunks: one},
		"files of a run":           {Kind: "error", RunID: 1, Files: file},
		"no rows":                  {Kind: "agent", SendID: 1},
	} {
		in.RoomID = room
		if err := store.InTx(ctx, db, func(tx pgx.Tx) error {
			_, err := store.AddOutbound(ctx, tx, in)
			return err
		}); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if n := scalar[int](t, db, "SELECT count(*) FROM outbound"); n != 0 {
		t.Errorf("%d rows added", n)
	}
}
