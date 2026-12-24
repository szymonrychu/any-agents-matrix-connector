package matrix

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/matrix/fakesynapse"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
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

// TestSync_HugeTimestampDoesNotBlock: an origin_server_ts that no timestamp can hold is replaced by
// the time of arrival; the room and its messages are stored and the sync goes on.
func TestSync_HugeTimestampDoesNotBlock(t *testing.T) {
	r := newRig(t, roomA)
	r.start(roomA)
	r.f.PostType(roomA, alice, "m.room.message", text("huge"), 9_000_000_000_000_000_000)
	r.f.PostType(roomA, alice, "m.room.message", text("negative"), -9_000_000_000_000_000_000)
	r.f.PostType(roomA, alice, "m.room.message", text("year 10000"), 253402300800000)
	r.f.Post(roomA, alice, text("next"))
	r.once()
	if got := r.bodies(); !slices.Equal(got, []string{"huge", "negative", "year 10000", "next"}) {
		t.Fatalf("bodies = %q", got)
	}
	if got := r.query("SELECT count(*)::text FROM inbound WHERE origin_ts > now() - interval '1 minute' AND origin_ts <= now() + interval '1 minute'"); got[0] != "3" {
		t.Errorf("arrival times = %v, want 3 of 4 rows (the normal one has the fake's old time)", got)
	}
}

// TestSync_OversizedMemberDoesNotBlock: a member id that no index can hold ends no transaction;
// the members around it are stored and the room goes on.
func TestSync_OversizedMemberDoesNotBlock(t *testing.T) {
	r := newRig(t, roomA)
	r.start(roomA)
	// Random-looking, so that the index cannot compress it below its row size limit.
	var sb strings.Builder
	sum := sha256.Sum256([]byte("seed"))
	for sb.Len() < 6000 {
		sum = sha256.Sum256(sum[:])
		sb.WriteString(hex.EncodeToString(sum[:]))
	}
	huge := "@" + sb.String() + ":example.com"
	r.f.SetMember(roomA, huge, "join", "Huge")
	r.f.SetMember(roomA, "@carol:example.com", "join", "Carol")
	r.f.SetState(roomA, "m.room.name", "", map[string]any{"name": strings.Repeat("n", 5000)})
	r.f.Post(roomA, alice, text("next"))
	r.once()
	if got := r.bodies(); !slices.Equal(got, []string{"next"}) {
		t.Errorf("bodies = %q", got)
	}
	if got := r.query("SELECT display_name FROM users WHERE user_id = '@carol:example.com'"); !slices.Equal(got, []string{"Carol"}) {
		t.Errorf("carol = %v", got)
	}
	if r.s.Skipped() == 0 {
		t.Error("the refused member was not counted")
	}
}

// TestSync_MetricsCountOnlyStoredEvents: an event whose savepoint failed counts nowhere.
func TestSync_MetricsCountOnlyStoredEvents(t *testing.T) {
	r := newRig(t, roomA)
	r.start(roomA)
	r.f.PostRaw(roomA, alice, `{"msgtype":"m.text","body":"x","extra":"\ud800"}`)
	r.f.Post(roomA, alice, text("ok"))
	r.once()
	if !slices.Equal(r.met.inbound, []string{"new:"}) {
		t.Errorf("inbound metric = %v, want only the stored event", r.met.inbound)
	}
}

// TestSync_RefusedRoomNameKeepsEncryption: a name that Postgres refuses costs the room only its
// name and alias; an encrypted room stays encrypted and its messages keep no text. The refusal is
// made by a trigger of the test database.
func TestSync_RefusedRoomNameKeepsEncryption(t *testing.T) {
	r := newRig(t, roomA)
	r.start(roomA)
	exec(t, r, `CREATE FUNCTION refuse_name() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN IF NEW.name = 'REFUSED' THEN RAISE EXCEPTION 'refused' USING ERRCODE = '22000'; END IF; RETURN NEW; END $$`)
	exec(t, r, "CREATE TRIGGER refuse_name BEFORE INSERT OR UPDATE ON rooms FOR EACH ROW EXECUTE FUNCTION refuse_name()")
	r.f.AddRoom(roomB, []fakesynapse.Event{
		fakesynapse.State("m.room.encryption", "", alice, map[string]any{"algorithm": "x"}),
		fakesynapse.State("m.room.name", "", alice, map[string]any{"name": "REFUSED"}),
	}, map[string]string{bot: "Bot", alice: "Alice"})
	r.once()
	room, err := store.RoomByID(t.Context(), r.db, roomB)
	if err != nil || !room.Encrypted || room.Kind == nil || *room.Kind != "matrix" || room.Name != nil || room.MemberCount != 2 {
		t.Fatalf("room = %+v, %v", room, err)
	}
	r.in.allow[roomB] = true
	r.f.Post(roomB, alice, text("secret"))
	r.once()
	got := r.query("SELECT reason || '/' || COALESCE(body, 'nobody') || '/' || COALESCE(raw::text, 'noraw') FROM inbound WHERE room_id = $1", roomB)
	if !slices.Equal(got, []string{"room_encrypted/nobody/noraw"}) {
		t.Errorf("rows = %v", got)
	}
}

// TestSync_RefusedRoomNameKeepsStoredNameAndAlias: when a new name is refused the stored name and
// alias stay, so a rule on the alias keeps matching.
func TestSync_RefusedRoomNameKeepsStoredNameAndAlias(t *testing.T) {
	r := newRig(t, roomA)
	r.f.AddAlias("#team:example.com", roomA)
	r.f.AddRoom(roomA, []fakesynapse.Event{
		fakesynapse.State("m.room.name", "", alice, map[string]any{"name": "Old"}),
		fakesynapse.State("m.room.canonical_alias", "", alice, map[string]any{"alias": "#team:example.com"}),
	}, map[string]string{bot: "Bot", alice: "Alice"})
	r.once()
	exec(t, r, `CREATE FUNCTION refuse_name() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN IF NEW.name = 'REFUSED' THEN RAISE EXCEPTION 'refused' USING ERRCODE = '22000'; END IF; RETURN NEW; END $$`)
	exec(t, r, "CREATE TRIGGER refuse_name BEFORE INSERT OR UPDATE ON rooms FOR EACH ROW EXECUTE FUNCTION refuse_name()")
	r.f.SetState(roomA, "m.room.name", "", map[string]any{"name": "REFUSED"})
	r.once()
	room, err := store.RoomByID(t.Context(), r.db, roomA)
	if err != nil || room.Name == nil || *room.Name != "Old" || room.Alias == nil || *room.Alias != "#team:example.com" {
		t.Errorf("room = %+v, %v", room, err)
	}
}
