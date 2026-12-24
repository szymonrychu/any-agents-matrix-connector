package store_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store/storetest"
)

const ownerRoom = "!owner:example.com"

func TestAlert_RowIsANoticeLinkedFromTheTable(t *testing.T) {
	pool := storetest.New(t)
	var a store.Alert
	if err := store.InTx(t.Context(), pool, func(tx pgx.Tx) (err error) {
		a, err = store.AddAlert(t.Context(), tx, store.NewAlert{Key: "key-00000001", Digest: "d1", Link: "https://agents.example.com/a/1", Room: ownerRoom, Text: "An agent waits."})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if a.State != "Queued" || a.OutboundID == 0 {
		t.Fatalf("alert = %+v", a)
	}
	var kind, txn, body, status string
	if err := pool.QueryRow(t.Context(), "SELECT kind, txn_id, body, status FROM outbound WHERE id = $1 AND room_id = $2", a.OutboundID, ownerRoom).Scan(&kind, &txn, &body, &status); err != nil {
		t.Fatal(err)
	}
	if kind != "notice" || status != "pending" || !strings.HasPrefix(txn, "kmc-a") || !strings.Contains(body, "An agent waits.") || !strings.Contains(body, "https://agents.example.com/a/1") {
		t.Errorf("outbound row = %s %s %s %q", kind, txn, status, body)
	}
}

func TestAlert_KeyIsUnique(t *testing.T) {
	pool := storetest.New(t)
	add := func(key string) error {
		return store.InTx(t.Context(), pool, func(tx pgx.Tx) error {
			_, err := store.AddAlert(t.Context(), tx, store.NewAlert{Key: key, Digest: "d", Link: "https://agents.example.com/a/1", Room: ownerRoom, Text: "x"})
			return err
		})
	}
	if err := add("key-00000001"); err != nil {
		t.Fatal(err)
	}
	if err := add("key-00000001"); err == nil {
		t.Fatal("the same key was stored twice")
	}
	if n := scalar[int](t, pool, "SELECT count(*) FROM outbound"); n != 1 {
		t.Fatalf("%d outbound rows after the refused second call, want 1", n)
	}
}

func TestHistory_AnAlertShowsOnlyTheFixedWordsAndTheLink(t *testing.T) {
	pool := storetest.New(t)
	var a store.Alert
	_ = store.InTx(t.Context(), pool, func(tx pgx.Tx) (err error) {
		a, err = store.AddAlert(t.Context(), tx, store.NewAlert{Key: "key-00000001", Digest: "d", Link: "https://agents.example.com/a/1", Room: ownerRoom, Text: "SECRET sentence from the service"})
		return err
	})
	exec(t, pool, "UPDATE outbound SET status = 'sent', event_id = '$alert' WHERE id = $1", a.OutboundID)
	other := addO(t, pool, ownerRoom, time.Now().Add(time.Second), "notice", "A chat request is waiting", nil, "$other", "")
	rows, _, err := store.FeedPage(t.Context(), pool, ownerRoom, store.FeedQuery{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	var seen int
	for _, r := range rows {
		if r.Kind != "o" || r.Body == nil {
			continue
		}
		switch r.ID {
		case a.OutboundID:
			seen++
			if *r.Body != "Alert from any-agents\nhttps://agents.example.com/a/1" {
				t.Errorf("alert body = %q", *r.Body)
			}
		case other:
			seen++
			if *r.Body != "A chat request is waiting" {
				t.Errorf("other notice body = %q", *r.Body)
			}
		}
	}
	if seen != 2 {
		t.Fatalf("saw %d of the 2 rows", seen)
	}
	// One item, asked for as the page before it and as the page after the one before it.
	pos, _ := store.FeedPosition(t.Context(), pool, ownerRoom, fmt.Sprintf("o%d", a.OutboundID))
	if pos == nil {
		t.Fatal("the alert has no position in the feed")
	}
	for name, q := range map[string]store.FeedQuery{"before": {Before: &store.FeedCursor{At: pos.At.Add(time.Millisecond), Kind: "o", ID: a.OutboundID}, Limit: 1}, "after": {After: &store.FeedCursor{At: pos.At.Add(-time.Millisecond), Kind: "o", ID: a.OutboundID}, Limit: 1}} {
		rs, _, err := store.FeedPage(t.Context(), pool, ownerRoom, q)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rs {
			if r.Body != nil && strings.Contains(*r.Body, "SECRET") {
				t.Errorf("%s: the text of the alert reached the feed", name)
			}
		}
	}
}

func TestRoomsServedBy(t *testing.T) {
	pool := storetest.New(t)
	s1, s2, s3 := uuid.New(), uuid.New(), uuid.New()
	exec(t, pool, "INSERT INTO runs (room_id, agent, kind, status, session_id, finished_at) VALUES ('!run:example.com', 'ns/a', 'first', 'done', $1, now())", s1)
	exec(t, pool, "INSERT INTO bindings (room_id, session_id, agent, origin, send_id, released_at, release_reason) VALUES ('!released:example.com', $1, 'ns/a', 'agent', 1, now(), 'new_conversation')", s1)
	exec(t, pool, "INSERT INTO bindings (room_id, session_id, agent, origin, send_id) VALUES ('!active:example.com', $1, 'ns/a', 'agent', 2)", s2)
	exec(t, pool, "INSERT INTO sends (session_id, kind, room_id, status) VALUES ($1, 'message', '!sent:example.com', 'sent')", s2)
	exec(t, pool, "INSERT INTO sends (session_id, kind, room_id, status) VALUES ($1, 'message', '!refused:example.com', 'refused')", s2)
	got, err := store.RoomsServedBy(t.Context(), pool, []uuid.UUID{s1, s2, s3})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"!run:example.com": true, "!released:example.com": true, "!active:example.com": true, "!sent:example.com": true}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for _, r := range got {
		if !want[r] {
			t.Errorf("unexpected room %s", r)
		}
	}
	if none, err := store.RoomsServedBy(t.Context(), pool, []uuid.UUID{s3}); err != nil || len(none) != 0 {
		t.Errorf("session without a room: %v %v", none, err)
	}
	if none, err := store.RoomsServedBy(t.Context(), pool, nil); err != nil || len(none) != 0 {
		t.Errorf("no sessions: %v %v", none, err)
	}
}

func TestRoomRequestsAbout(t *testing.T) {
	pool := storetest.New(t)
	s1 := uuid.New()
	exec(t, pool, "INSERT INTO room_requests (action, status, room_id, session_id, agent) VALUES ('invite', 'done', '!r:example.com', $1, 'ns/a')", s1)
	exec(t, pool, "INSERT INTO room_requests (action, status, room_id) VALUES ('accept', 'confirmed', '!page:example.com')")
	for name, tc := range map[string]struct {
		room     string
		sessions []uuid.UUID
		agent    string
		want     bool
	}{
		"by the session":             {"!r:example.com", []uuid.UUID{s1}, "", true},
		"by the agent":               {"!r:example.com", nil, "ns/a", true},
		"other session":              {"!r:example.com", []uuid.UUID{uuid.New()}, "ns/b", false},
		"other room":                 {"!x:example.com", []uuid.UUID{s1}, "ns/a", false},
		"made by the page, no maker": {"!page:example.com", []uuid.UUID{s1}, "ns/a", false},
	} {
		got, err := store.RoomRequestedBy(t.Context(), pool, tc.room, tc.sessions, tc.agent)
		if err != nil || got != tc.want {
			t.Errorf("%s: %v %v, want %v", name, got, err, tc.want)
		}
	}
}
