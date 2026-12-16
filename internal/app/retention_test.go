package app

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/szymonrychu/kagent-matrix-connector/internal/settings"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings/settingstest"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store/storetest"
)

func ids(t *testing.T, db store.DB, sql string) []int64 {
	t.Helper()
	rows, err := db.Query(context.Background(), sql)
	if err != nil {
		t.Fatal(err)
	}
	list, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		t.Fatal(err)
	}
	return list
}

func insert(t *testing.T, db store.DB, sql string, args ...any) int64 {
	t.Helper()
	var id int64
	if err := db.QueryRow(context.Background(), sql+" RETURNING id", args...).Scan(&id); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return id
}

// TestRetention ports test_prune (runs, outbound, sends, messages) and
// test_prune_released_bindings: settled rows older than the cutoff go, open and newer ones stay,
// and so do notes, rules and settings.
func TestRetention(t *testing.T) {
	db := storetest.New(t)
	ctx := t.Context()
	now := time.Now()
	cutoff := now.Add(-24 * time.Hour)
	old := now.Add(-72 * time.Hour)

	run := func(room, status string, started time.Time, finished *time.Time) int64 {
		return insert(t, db, "INSERT INTO runs (room_id, agent, kind, status, started_at, finished_at) VALUES ($1, 'kagent/chat', 'first', $2, $3, $4)",
			room, status, started, finished)
	}
	doneOld := run("!1:example.com", "done", old, &old)
	doneNew := run("!2:example.com", "done", now, &now)
	openOld := run("!3:example.com", "running", old, nil)
	run("!4:example.com", "failed", old, &old)
	insert(t, db, "INSERT INTO questions (run_id, ask_id, kind, payload) VALUES ($1, 'a', 'question', '{}')", doneOld)

	out := func(status string, created time.Time) int64 {
		return insert(t, db, "INSERT INTO outbound (room_id, run_id, kind, body, txn_id, status, created_at) VALUES ('!r:example.com', $1, 'agent', 'x', $2, $3, $4)",
			doneNew, uuid.NewString(), status, created)
	}
	out("sent", old)
	out("failed", old)
	oPending := out("pending", old)
	oNew := out("sent", now)

	msg := func(status string, received time.Time) int64 {
		return insert(t, db, "INSERT INTO inbound (event_id, room_id, sender, body, status, received_at) VALUES ($1, '!r:example.com', '@a:example.com', 'x', $2, $3)",
			"$"+uuid.NewString(), status, received)
	}
	msg("handled", old)
	msg("ignored", old)
	msg("failed", old)
	mNew := msg("new", old)
	mProgress := msg("in-progress", old)
	mRecent := msg("handled", now)

	send := func(status string, created time.Time) int64 {
		return insert(t, db, "INSERT INTO sends (session_id, kind, room_id, text, status, created_at) VALUES ($1, 'message', '!r:example.com', 'x', $2, $3)",
			uuid.New(), status, created)
	}
	sSent := send("sent", old)
	send("failed", old)
	send("refused", old)
	sQueued := send("queued", old)
	sNew := send("sent", now)
	if _, err := db.Exec(ctx, "INSERT INTO send_files (send_id, position, upload_id, name, mime, msgtype, size, sha256) VALUES ($1, 0, $2, 'a', 'text/plain', 'm.file', 1, 'x')",
		sSent, uuid.New()); err != nil {
		t.Fatal(err)
	}

	insert(t, db, "INSERT INTO attachment_fetches (room_id, inbound_id, session_id, created_at) VALUES ('!r:example.com', 1, $1, $2)", uuid.New(), old)
	fNew := insert(t, db, "INSERT INTO attachment_fetches (room_id, inbound_id, session_id, created_at) VALUES ('!r:example.com', 1, $1, $2)", uuid.New(), now)

	bind := func(room string, session *uuid.UUID, runID int64, released *time.Time) int64 {
		return insert(t, db, "INSERT INTO bindings (room_id, session_id, origin, run_id, created_at, released_at) VALUES ($1, $2, 'inbound', $3, $4, $5)",
			room, session, runID, old, released)
	}
	s1, s2, s3 := uuid.New(), uuid.New(), uuid.New()
	activeOld := bind("!a:example.com", &s1, 1, nil)
	bind("!b:example.com", &s2, 2, &old)
	releasedNew := bind("!c:example.com", &s3, 3, &now)
	bind("!d:example.com", nil, 4, &old)

	sets := settingstest.Tables(t, db, settings.DefaultValues())
	if _, err := sets.AddRule(ctx, store.AccessRule{List: "allow", Kind: "room", Value: "!r:example.com"}); err != nil {
		t.Fatal(err)
	}
	if err := sets.PatchRoom(ctx, "!r:example.com", store.RoomSettingsPatch{Paused: store.Put(true)}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, "INSERT INTO room_note_sections (room_id, section, body, version, updated_at) VALUES ('!r:example.com', 'preferences', 'x', 1, $1)", old); err != nil {
		t.Fatal(err)
	}
	if err := sets.PatchConnector(ctx, settings.ConnectorPatch{DefaultAgent: store.Put("kagent/chat")}); err != nil {
		t.Fatal(err)
	}
	settingstest.Backdate(t, db, old) // a clean-up by age must keep what is configured, however old

	if _, err := prune(ctx, db, cutoff); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		sql  string
		want []int64
	}{
		"runs":               {"SELECT id FROM runs ORDER BY id", []int64{doneNew, openOld}},
		"outbound":           {"SELECT id FROM outbound ORDER BY id", []int64{oPending, oNew}},
		"inbound":            {"SELECT id FROM inbound ORDER BY id", []int64{mNew, mProgress, mRecent}},
		"sends":              {"SELECT id FROM sends ORDER BY id", []int64{sQueued, sNew}},
		"attachment_fetches": {"SELECT id FROM attachment_fetches ORDER BY id", []int64{fNew}},
		"bindings":           {"SELECT id FROM bindings ORDER BY id", []int64{activeOld, releasedNew}},
	} {
		if got := ids(t, db, c.sql); !slices.Equal(got, c.want) {
			t.Errorf("%s = %v, want %v", name, got, c.want)
		}
	}
	for name, sql := range map[string]string{
		"questions of deleted runs": "SELECT count(*) FROM questions",
		"files of deleted sends":    "SELECT count(*) FROM send_files",
	} {
		if n := ids(t, db, sql)[0]; n != 0 {
			t.Errorf("%s: %d left", name, n)
		}
	}
	if n := ids(t, db, "SELECT count(*) FROM room_note_sections")[0]; n != 1 {
		t.Errorf("notes: %d rows, want 1", n)
	}
	snap, err := sets.Current(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(snap.Rules()); n != 1 {
		t.Errorf("rules: %d, want 1", n)
	}
	if !snap.Room("!r:example.com").Paused {
		t.Error("the settings of the room are gone")
	}
	if snap.Connector().DefaultAgent != "kagent/chat" {
		t.Error("the default agent is gone")
	}
	if n, err := prune(ctx, db, cutoff); err != nil || n != 0 {
		t.Errorf("second prune = %d, %v; want 0", n, err)
	}
}

// retentionValues are the settings with a retention of days.
func retentionValues(days int) settings.Values {
	v := settings.DefaultValues()
	v.Limits.History.RetentionDays = days
	return v
}

// A failed pass logs the kind of the error (the SQLSTATE), never its text: the text of a database
// error can hold the values of the row.
func TestRetention_LogsErrorKindOnly(t *testing.T) {
	db := storetest.New(t)
	if _, err := db.Exec(t.Context(), "DROP TABLE attachment_fetches CASCADE"); err != nil {
		t.Fatal(err)
	}
	var buf syncBuffer
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- retain(ctx, db, settings.NewMemory(retentionValues(1)), slog.New(slog.NewTextHandler(&buf, nil)))
	}()
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(buf.String(), "retention failed") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	got := buf.String()
	if !strings.Contains(got, "sqlstate 42P01") || strings.Contains(got, "attachment_fetches") {
		t.Errorf("log = %q, want the SQLSTATE and not the text of the error", got)
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
