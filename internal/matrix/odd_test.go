package matrix

import (
	"github.com/jackc/pgx/v5"

	"slices"
	"strings"
	"testing"

	"github.com/szymonrychu/kagent-matrix-connector/internal/matrix/fakesynapse"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
)

// TestSync_NulEventDoesNotBlock: NUL in a body, in a display name of a room that withholds its
// text and in a field of the raw event is cleaned, and the next message is stored once.
func TestSync_NulEventDoesNotBlock(t *testing.T) {
	r := newRig(t, roomA)
	r.start(roomA)
	r.f.AddRoom(roomB, []fakesynapse.Event{fakesynapse.State("m.room.encryption", "", alice, map[string]any{"algorithm": "x"})},
		map[string]string{bot: "Bot", alice: "Alice"})
	r.once()
	r.f.SetMember(roomB, alice, "join", "Al\x00ice")
	r.f.Post(roomA, alice, text("a\x00b"))
	r.f.Post(roomA, alice, map[string]any{"msgtype": "m.text", "body": "raw", "extra": "x\x00y"})
	r.f.Post(roomB, alice, text("secret\x00"))
	r.f.Post(roomA, alice, text("next"))
	r.once()
	r.once()
	if got := r.bodies(); !slices.Equal(got, []string{"a\uFFFDb", "raw", "next", "<null>"}) {
		t.Errorf("bodies = %q", got)
	}
	if got := r.query("SELECT display_name FROM users WHERE user_id = $1", alice); !slices.Equal(got, []string{"Al\uFFFDice"}) {
		t.Errorf("display name = %q", got)
	}
	if got := r.query("SELECT (raw->'content'->>'extra') FROM inbound WHERE body = 'raw'"); !slices.Equal(got, []string{"x\uFFFDy"}) {
		t.Errorf("raw = %q", got)
	}
}

// TestSync_UnstorableEventIsSkipped: an event that Postgres refuses for its own data (a lone
// surrogate escape in jsonb) is skipped with its id and SQLSTATE logged, and counted; the next
// message of the same response is stored.
func TestSync_UnstorableEventIsSkipped(t *testing.T) {
	r := newRig(t, roomA)
	r.start(roomA)
	bad := r.f.PostRaw(roomA, alice, `{"msgtype":"m.text","body":"x","extra":"\ud800"}`)
	r.f.Post(roomA, alice, text("next"))
	r.once()
	if got := r.bodies(); !slices.Equal(got, []string{"next"}) {
		t.Fatalf("bodies = %q", got)
	}
	if r.s.Skipped() != 1 {
		t.Errorf("skipped = %d, want 1", r.s.Skipped())
	}
	l := r.log.String()
	if !strings.Contains(l, bad) || !strings.Contains(l, "22") || strings.Contains(l, "ud800") {
		t.Errorf("log = %s", l)
	}
}

func TestSync_UnparsableEventIsCounted(t *testing.T) {
	r := newRig(t, roomA)
	r.start(roomA)
	r.f.Post(roomA, alice, text("ok"))
	resp := &syncResponse{NextBatch: "s99"}
	resp.Rooms.Join = map[string]*joinedRoom{roomA: {}}
	resp.Rooms.Join[roomA].Timeline.Events = append(resp.Rooms.Join[roomA].Timeline.Events, []byte(`{"type": `), []byte(`[1]`))
	r.s.rooms = map[string]store.Room{}
	if err := store.InTx(t.Context(), r.db, func(tx pgx.Tx) error { return r.s.apply(t.Context(), tx, resp, true, nil, nil, r.s.now()) }); err != nil {
		t.Fatal(err)
	}
	if r.s.Skipped() != 2 || !strings.Contains(r.log.String(), "not parseable") {
		t.Errorf("skipped %d, log %s", r.s.Skipped(), r.log)
	}
}
