package store_test

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store/storetest"
)

func TestInsertSendAndGet(t *testing.T) {
	p := storetest.New(t)
	session := uuid.New()
	text, reply, ev := "hello", "m3", "$e"
	id, err := store.InsertSend(t.Context(), p, store.NewSend{SessionID: session, Agent: "ns/a", Kind: "message", RoomID: "!a:x", Text: &text, ReplyTo: &reply, RefEventID: &ev})
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.SendByID(t.Context(), p, id)
	if err != nil || s == nil {
		t.Fatalf("%v %v", s, err)
	}
	if s.SessionID != session || *s.Agent != "ns/a" || s.Kind != "message" || *s.Text != "hello" || *s.ReplyTo != "m3" || *s.RefEventID != "$e" || s.Status != "queued" || s.EventID != nil {
		t.Errorf("send = %+v", s)
	}
	if got, err := store.SendByID(t.Context(), p, id+1); err != nil || got != nil {
		t.Errorf("unknown send = %v %v", got, err)
	}
	if _, err := store.InsertSend(t.Context(), p, store.NewSend{SessionID: session, Kind: "other", RoomID: "!a:x"}); err == nil {
		t.Error("a kind other than message and reaction was stored")
	}
}

func TestRecentSendsCountsAnyStatusInTheWindow(t *testing.T) {
	p := storetest.New(t)
	session := uuid.New()
	for _, status := range []string{"queued", "sent", "failed", "refused"} {
		id, _ := store.InsertSend(t.Context(), p, store.NewSend{SessionID: session, Kind: "message", RoomID: "!a:x", Text: &status})
		if _, err := p.Exec(t.Context(), "UPDATE sends SET status = $2 WHERE id = $1", id, status); err != nil {
			t.Fatal(err)
		}
	}
	other, _ := store.InsertSend(t.Context(), p, store.NewSend{SessionID: uuid.New(), Kind: "message", RoomID: "!a:x"})
	_ = other
	if n, _ := store.RecentSends(t.Context(), p, session, 60); n != 4 {
		t.Errorf("recent = %d", n)
	}
	if _, err := p.Exec(t.Context(), "UPDATE sends SET created_at = now() - interval '2 minutes' WHERE session_id = $1", session); err != nil {
		t.Fatal(err)
	}
	if n, _ := store.RecentSends(t.Context(), p, session, 60); n != 0 {
		t.Errorf("recent after the window = %d", n)
	}
}

func TestDuplicateSendComparesFiles(t *testing.T) {
	p := storetest.New(t)
	session := uuid.New()
	text := "same"
	s := store.NewSend{SessionID: session, Kind: "message", RoomID: "!a:x", Text: &text}
	id, _ := store.InsertSend(t.Context(), p, s)
	if d, _ := store.DuplicateSend(t.Context(), p, s, 60, nil, 0); d == nil || d.ID != id {
		t.Fatalf("duplicate = %v", d)
	}
	if _, err := p.Exec(t.Context(), `INSERT INTO send_files (send_id, position, upload_id, name, mime, msgtype, size, sha256)
		VALUES ($1, 0, gen_random_uuid(), 'f', 'text/plain', 'm.file', 1, 'x')`, id); err != nil {
		t.Fatal(err)
	}
	if d, _ := store.DuplicateSend(t.Context(), p, s, 60, nil, 0); d != nil {
		t.Errorf("a send with files is the duplicate of one without: %v", d)
	}
	if d, _ := store.DuplicateSend(t.Context(), p, s, 60, []string{"x"}, 0); d == nil || d.ID != id {
		t.Errorf("same hashes: %v", d)
	}
	if d, _ := store.DuplicateSend(t.Context(), p, s, 60, []string{"x"}, id); d != nil {
		t.Errorf("the excepted send matched: %v", d)
	}
	var upload uuid.UUID
	if err := p.QueryRow(t.Context(), "SELECT upload_id FROM send_files WHERE send_id = $1", id).Scan(&upload); err != nil {
		t.Fatal(err)
	}
	if d, _ := store.DuplicateSendOfUploads(t.Context(), p, s, 60, []uuid.UUID{upload}); d == nil || d.ID != id {
		t.Errorf("same uploads: %v", d)
	}
	if d, _ := store.DuplicateSendOfUploads(t.Context(), p, s, 60, []uuid.UUID{uuid.New()}); d != nil {
		t.Errorf("other uploads: %v", d)
	}
}

func TestRoomSendSizes(t *testing.T) {
	p := storetest.New(t)
	text := "t"
	for _, st := range []string{"queued", "refused", "failed"} {
		id, _ := store.InsertSend(t.Context(), p, store.NewSend{SessionID: uuid.New(), Kind: "message", RoomID: "!a:x", Text: &text})
		if _, err := p.Exec(t.Context(), "UPDATE sends SET status = $2 WHERE id = $1", id, st); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.InsertSend(t.Context(), p, store.NewSend{SessionID: uuid.New(), Kind: "message", RoomID: "!b:x", Text: &text}); err != nil {
		t.Fatal(err)
	}
	sizes, err := store.RoomSendSizes(t.Context(), p, "!a:x", 3600)
	if err != nil || len(sizes) != 2 {
		t.Errorf("sizes = %v %v: refused sends and other rooms do not count", sizes, err)
	}
}

func TestOutboundTransitionsAreGuarded(t *testing.T) {
	p := storetest.New(t)
	ids := addRows(t, p, "a", "b", "c")
	if ok, _ := store.MarkOutboundSent(t.Context(), p, ids[0], "$e1"); !ok {
		t.Fatal("not sent")
	}
	if ok, _ := store.MarkOutboundSent(t.Context(), p, ids[0], "$e2"); ok {
		t.Error("a sent row was sent again")
	}
	if ok, _ := store.MarkOutboundFailed(t.Context(), p, ids[0], "late"); ok {
		t.Error("a sent row failed")
	}
	if ok, _ := store.MarkOutboundFailed(t.Context(), p, ids[1], "rejected"); !ok {
		t.Error("not failed")
	}
	if ok, _ := store.MarkOutboundSent(t.Context(), p, ids[1], "$e3"); ok {
		t.Error("a failed row was sent")
	}
	pending, err := store.PendingOutbound(t.Context(), p, 10)
	if err != nil || len(pending) != 1 || pending[0].ID != ids[2] {
		t.Errorf("pending = %+v %v", pending, err)
	}
	if err := store.MarkOutboundTried(t.Context(), p, ids[2]); err != nil {
		t.Fatal(err)
	}
	first := mustFirstTry(t, p, ids[2])
	if err := store.MarkOutboundTried(t.Context(), p, ids[2]); err != nil {
		t.Fatal(err)
	}
	if !mustFirstTry(t, p, ids[2]).Equal(first) {
		t.Error("the first try moved")
	}
	if taken, _ := store.OutboundEventTaken(t.Context(), p, "$e1"); !taken {
		t.Error("an event of a row is not taken")
	}
	if taken, _ := store.OutboundEventTaken(t.Context(), p, "$other"); taken {
		t.Error("an unknown event is taken")
	}
}

func addRows(t *testing.T, p pgxQuerier, bodies ...string) []int64 {
	t.Helper()
	var out []int64
	for n, b := range bodies {
		var id int64
		if err := p.QueryRow(t.Context(), "INSERT INTO outbound (room_id, kind, body, txn_id, status) VALUES ('!a:x', 'notice', $1, $2, 'pending') RETURNING id",
			b, "kmc-d1-"+strings.Repeat("x", n)).Scan(&id); err != nil {
			t.Fatal(err)
		}
		out = append(out, id)
	}
	return out
}

type pgxQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func TestSettleSends(t *testing.T) {
	p := storetest.New(t)
	text := "x"
	newSend := func() int64 {
		id, err := store.InsertSend(t.Context(), p, store.NewSend{SessionID: uuid.New(), Kind: "message", RoomID: "!a:x", Text: &text})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	allSent, partly, open := newSend(), newSend(), newSend()
	rows := func(send int64, statuses ...string) {
		for n, st := range statuses {
			var event, reason *string
			if st == "sent" {
				event = new("$ev" + strconv.FormatInt(send, 10) + "-" + strconv.Itoa(n))
			}
			if st == "failed" {
				reason = new("forbidden")
			}
			if _, err := p.Exec(t.Context(), `INSERT INTO outbound (room_id, send_id, kind, body, txn_id, status, event_id, reason)
				VALUES ('!a:x', $1, 'agent', 'b', $2, $3, $4, $5)`, send, "kmc-s"+strconv.FormatInt(send, 10)+"-"+strconv.Itoa(n), st, event, reason); err != nil {
				t.Fatal(err)
			}
		}
	}
	rows(allSent, "sent", "sent")
	rows(partly, "sent", "failed")
	rows(open, "sent", "pending")
	var n int
	err := store.InTx(t.Context(), p, func(tx pgx.Tx) (err error) { n, err = store.SettleSends(t.Context(), tx); return })
	if err != nil || n != 2 {
		t.Fatalf("settled %d, %v", n, err)
	}
	status := func(id int64) string {
		s, _ := store.SendByID(t.Context(), p, id)
		return s.Status + ":" + deref(s.Reason) + ":" + deref(s.EventID)
	}
	if got := status(allSent); !strings.HasPrefix(got, "sent::$ev") || !strings.HasSuffix(got, "-0") {
		t.Errorf("all sent = %s (the event is the first row's)", got)
	}
	if got := status(partly); got != "failed:forbidden:" {
		t.Errorf("partly = %s", got)
	}
	if got := status(open); !strings.HasPrefix(got, "queued") {
		t.Errorf("open = %s", got)
	}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func TestPutNoteSection(t *testing.T) {
	p := storetest.New(t)
	put := func(room, section, body string, version int) (store.RoomNoteSection, error) {
		var row store.RoomNoteSection
		err := store.InTx(t.Context(), p, func(tx pgx.Tx) (err error) {
			row, err = store.PutNoteSection(t.Context(), tx, room, section, body, version, "ns/a", 1000, 1000)
			return
		})
		return row, err
	}
	row, err := put("!a:x", "requests", "- x", 0)
	if err != nil || row.Version != 1 || row.Body != "- x" || *row.UpdatedBy != "ns/a" {
		t.Fatalf("created = %+v %v", row, err)
	}
	row, err = put("!a:x", "requests", "- y", 1)
	if err != nil || row.Version != 2 || row.Body != "- y" {
		t.Fatalf("updated = %+v %v", row, err)
	}
	if rows, _ := store.NoteSections(t.Context(), p, "!a:x"); len(rows) != 1 || rows[0].Body != "- y" {
		t.Errorf("rows = %+v", rows)
	}
	for _, c := range []struct{ expected, current int }{{0, 2}, {5, 2}} {
		_, err := put("!a:x", "requests", "other", c.expected)
		var conflict *store.VersionConflictError
		if !errors.As(err, &conflict) || conflict.Expected != c.expected || conflict.Current != c.current {
			t.Errorf("expected %d: %v", c.expected, err)
		}
	}
	if rows, _ := store.NoteSections(t.Context(), p, "!a:x"); rows[0].Body != "- y" || rows[0].Version != 2 {
		t.Errorf("a conflict changed the row: %+v", rows)
	}
	if _, err := put("!b:x", "requests", "b", 0); err != nil {
		t.Fatal(err)
	}
	a, _ := store.NoteSections(t.Context(), p, "!a:x")
	b, _ := store.NoteSections(t.Context(), p, "!b:x")
	if len(a) != 1 || a[0].Body != "- y" || len(b) != 1 || b[0].Body != "b" {
		t.Errorf("rooms are not separate: %v %v", a, b)
	}
	if got, _ := store.NoteSections(t.Context(), p, "!none:x"); len(got) != 0 {
		t.Errorf("unwritten room = %v", got)
	}
}

func mustFirstTry(t *testing.T, p pgxQuerier, id int64) time.Time {
	t.Helper()
	var at time.Time
	if err := p.QueryRow(t.Context(), "SELECT first_try_at FROM outbound WHERE id = $1", id).Scan(&at); err != nil {
		t.Fatal(err)
	}
	return at
}
