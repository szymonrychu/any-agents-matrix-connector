package roomactions_test

import (
	"errors"
	"regexp"
	"testing"

	"github.com/szymonrychu/kagent-matrix-connector/internal/config"
	"github.com/szymonrychu/kagent-matrix-connector/internal/roomactions"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings/settingstest"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store/storetest"
)

const (
	bot   = "@bot:example.com"
	alice = "@facebook_111:example.com"
	room  = "!dm:example.com"
)

func newEnv(t *testing.T) roomactions.Env {
	t.Helper()
	pool := storetest.New(t)
	v := settings.DefaultValues()
	return roomactions.Env{Pool: pool, Settings: settingstest.Tables(t, pool, v),
		Identity: config.Identity{UserID: bot, PuppetPattern: regexp.MustCompile(`^@facebook_(?P<id>[0-9]+):`)}}
}

func addRoom(t *testing.T, e roomactions.Env, id, kind, membership string, encrypted, messageRequest bool) store.Room {
	t.Helper()
	if _, err := e.Pool.Exec(t.Context(), `INSERT INTO rooms (room_id, kind, membership, encrypted, message_request, member_count)
		VALUES ($1, $2, $3, $4, $5, 2)`, id, kind, membership, encrypted, messageRequest); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Pool.Exec(t.Context(), "INSERT INTO users (user_id, display_name, facebook_id) VALUES ($1, 'Alice Example', '111') ON CONFLICT DO NOTHING", alice); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Pool.Exec(t.Context(), "INSERT INTO room_members (room_id, user_id, membership, display_name) VALUES ($1, $2, 'join', 'Alice Example')", id, alice); err != nil {
		t.Fatal(err)
	}
	r, err := store.RoomByID(t.Context(), e.Pool, id)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestAllow_NeedsAnAgentAndWritesNothingWithout(t *testing.T) {
	e := newEnv(t)
	r := addRoom(t, e, room, "dm", "join", false, false)
	res, err := e.Allow(t.Context(), r, roomactions.AllowOpts{Note: "n"})
	if err != nil || res != roomactions.NoAgent {
		t.Fatalf("got %v %v, want NoAgent", res, err)
	}
	snap, _ := e.Settings.Current(t.Context())
	if len(snap.Rules()) != 0 {
		t.Fatal("a rule was written for a chat without an agent")
	}
}

func TestAllow_OpensAndRepeats(t *testing.T) {
	e := newEnv(t)
	r := addRoom(t, e, room, "dm", "join", false, false)
	for range 2 {
		res, err := e.Allow(t.Context(), r, roomactions.AllowOpts{Agent: "ns/helper", Trigger: "all", Note: "allowed over the API"})
		if err != nil || res != roomactions.Allowed {
			t.Fatalf("got %v %v, want Allowed", res, err)
		}
	}
	snap, _ := e.Settings.Current(t.Context())
	if rules := snap.Rules(); len(rules) != 1 || rules[0].Value != room || *rules[0].Note != "allowed over the API" {
		t.Fatalf("rules = %+v", rules)
	}
	if a := snap.Room(room); *a.Agent != "ns/helper" || *a.Trigger != "all" {
		t.Fatalf("room = %+v", a)
	}
}

func TestAllow_MessageRequestQueuesOneAccept(t *testing.T) {
	e := newEnv(t)
	r := addRoom(t, e, room, "dm", "invite", false, true)
	for range 2 {
		res, err := e.Allow(t.Context(), r, roomactions.AllowOpts{Agent: "ns/helper"})
		if err != nil || res != roomactions.AllowedAccepting {
			t.Fatalf("got %v %v, want AllowedAccepting", res, err)
		}
	}
	var n int
	if err := e.Pool.QueryRow(t.Context(), "SELECT count(*) FROM room_requests WHERE action = 'accept' AND room_id = $1", room).Scan(&n); err != nil || n != 1 {
		t.Fatalf("accept requests = %d %v, want 1", n, err)
	}
}

func TestAllow_ADenyRuleKeepsItShutAndNothingIsAccepted(t *testing.T) {
	e := newEnv(t)
	r := addRoom(t, e, room, "dm", "invite", false, true)
	if _, err := e.Settings.AddRule(t.Context(), store.AccessRule{List: "deny", Kind: "user", Value: alice}); err != nil {
		t.Fatal(err)
	}
	res, err := e.Allow(t.Context(), r, roomactions.AllowOpts{Agent: "ns/helper"})
	if err != nil || res != roomactions.StillBlocked {
		t.Fatalf("got %v %v, want StillBlocked", res, err)
	}
	var n int
	_ = e.Pool.QueryRow(t.Context(), "SELECT count(*) FROM room_requests").Scan(&n)
	if n != 0 {
		t.Fatalf("%d requests were queued for a chat that stays shut", n)
	}
}

func TestNever(t *testing.T) {
	e := newEnv(t)
	enc := addRoom(t, e, "!enc:example.com", "dm", "join", true, false)
	sys := addRoom(t, e, "!sys:example.com", "infrastructure", "join", false, false)
	for _, r := range []store.Room{enc, sys} {
		if _, err := e.Allow(t.Context(), r, roomactions.AllowOpts{Agent: "ns/helper"}); !errors.Is(err, roomactions.ErrNever) {
			t.Errorf("allow %s: %v", r.RoomID, err)
		}
		if err := e.Block(t.Context(), r, "n"); !errors.Is(err, roomactions.ErrNever) {
			t.Errorf("block %s: %v", r.RoomID, err)
		}
	}
}

func TestBlock_AddsTheDenyRuleOnce(t *testing.T) {
	e := newEnv(t)
	r := addRoom(t, e, room, "dm", "join", false, false)
	for range 2 {
		if err := e.Block(t.Context(), r, "blocked over the API"); err != nil {
			t.Fatal(err)
		}
	}
	snap, _ := e.Settings.Current(t.Context())
	if rules := snap.Rules(); len(rules) != 1 || rules[0].List != "deny" || rules[0].Value != room {
		t.Fatalf("rules = %+v", rules)
	}
}

func TestDecide(t *testing.T) {
	e := newEnv(t)
	row, err := store.AddRoomRequest(t.Context(), e.Pool, store.NewRoomRequest{Action: "open", Status: store.RequestPending, TargetKind: "matrix", Target: alice})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Decide(t.Context(), roomactions.Decision{ID: row.ID, Approve: true, Seen: "stale", By: "person:x"}); !errors.Is(err, roomactions.ErrChanged) {
		t.Fatalf("stale seen: %v", err)
	}
	if _, err := e.Decide(t.Context(), roomactions.Decision{ID: 999, Approve: true, Seen: "x"}); !errors.Is(err, roomactions.ErrGone) {
		t.Fatalf("unknown: %v", err)
	}
	seen := roomactions.RequestToken(row)
	if _, err := e.Decide(t.Context(), roomactions.Decision{ID: row.ID, Approve: true, Seen: seen, By: "person:x"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Decide(t.Context(), roomactions.Decision{ID: row.ID, Approve: false, Seen: seen, By: "person:x"}); !errors.Is(err, roomactions.ErrDecided) {
		t.Fatalf("second decision: %v", err)
	}
}
