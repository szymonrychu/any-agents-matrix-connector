package matrix

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/szymonrychu/kagent-matrix-connector/internal/config"
	"github.com/szymonrychu/kagent-matrix-connector/internal/contract"
	"github.com/szymonrychu/kagent-matrix-connector/internal/crash"
	"github.com/szymonrychu/kagent-matrix-connector/internal/matrix/fakesynapse"
	"github.com/szymonrychu/kagent-matrix-connector/internal/policy"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
)

func TestSync_FirstSyncStoresDirectoryNotMessages(t *testing.T) {
	r := newRig(t, roomA)
	r.f.AddRoom(roomA, []fakesynapse.Event{fakesynapse.State("m.room.name", "", alice, map[string]any{"name": "Team"})},
		map[string]string{bot: "Bot", alice: "Alice"})
	r.f.Post(roomA, alice, text("old"))
	r.once()
	if got := r.bodies(); len(got) != 0 {
		t.Errorf("first sync stored %v", got)
	}
	room, err := store.RoomByID(t.Context(), r.db, roomA)
	if err != nil || room.Membership != "join" || room.Name == nil || *room.Name != "Team" || room.Kind == nil || *room.Kind != "matrix" {
		t.Fatalf("room = %+v, %v", room, err)
	}
	if got := r.query("SELECT display_name FROM users WHERE user_id = $1", alice); !slices.Equal(got, []string{"Alice"}) {
		t.Errorf("users = %v", got)
	}
	r.f.Post(roomA, alice, text("hello"))
	r.once()
	if got := r.bodies(); !slices.Equal(got, []string{"hello"}) {
		t.Errorf("bodies = %v", got)
	}
}

func TestSync_InviteThenJoinClassifiesDM(t *testing.T) {
	r := newRig(t)
	r.f.AddRoom(roomA, []fakesynapse.Event{
		fakesynapse.State("m.bridge", "x", bridge, map[string]any{"com.beeper.room_type.v2": "dm", "channel": map[string]any{"com.beeper.message_request": true}}),
	}, map[string]string{alice: "Alice", bridge: "Bridge"})
	r.f.Invite(roomA, alice)
	r.once()
	room, _ := store.RoomByID(t.Context(), r.db, roomA)
	if room.Membership != "invite" || room.Inviter == nil || *room.Inviter != alice {
		t.Fatalf("invited room = %+v", room)
	}
	r.in.join[roomA] = true
	r.once() // joins at the end of this sync
	r.once()
	room, _ = store.RoomByID(t.Context(), r.db, roomA)
	if room.Membership != "join" || *room.Kind != "dm" || !room.MessageRequest || *room.Name != "Alice" {
		t.Errorf("joined room = %+v", room)
	}
}

func inviteNames(t *testing.T, r *rig) (name, claim *string, membership string) {
	t.Helper()
	room, err := store.RoomByID(t.Context(), r.db, roomA)
	if err != nil {
		t.Fatal(err)
	}
	if got := r.query("SELECT name FROM room_invites WHERE room_id = $1", roomA); len(got) == 1 {
		claim = &got[0]
	}
	return room.Name, claim, room.Membership
}

// The inviter's name goes to room_invites, never to rooms.name, which tools and the prompt read.
func TestSync_InviteStoresInviterNameApart(t *testing.T) {
	r := newRig(t)
	r.f.AddRoom(roomA, []fakesynapse.Event{fakesynapse.State("m.room.name", "", alice, map[string]any{"name": "Team"})},
		map[string]string{alice: "Alice"})
	r.f.Invite(roomA, alice)
	r.once()
	name, invite, m := inviteNames(t, r)
	if m != "invite" || name != nil || invite == nil || *invite != "Team" {
		t.Fatalf("name %v room_invites %v membership %s", name, invite, m)
	}
	// after the join the name comes from the room's state and the claim is gone
	r.f.SetState(roomA, "m.room.name", "", map[string]any{"name": "Team renamed"})
	r.in.join[roomA] = true
	r.once()
	r.once()
	name, invite, m = inviteNames(t, r)
	if m != "join" || name == nil || *name != "Team renamed" || invite != nil {
		t.Errorf("name %v room_invites %v membership %s", name, invite, m)
	}
}

func TestSync_InviteNameIsCleaned(t *testing.T) {
	long := strings.Repeat("x", 300)
	for _, c := range []struct{ in, want string }{
		{"Te\u0000am\n\tchat\x1b[31m \u202etxt\u2066 end", "Team chat[31m txt end"},
		{long, strings.Repeat("x", 100)},
		{"\u0000\u202e", ""},
	} {
		r := newRig(t)
		r.f.AddRoom(roomA, []fakesynapse.Event{fakesynapse.State("m.room.name", "", alice, map[string]any{"name": c.in})},
			map[string]string{alice: "Alice"})
		r.f.Invite(roomA, alice)
		r.once()
		name, invite, m := inviteNames(t, r)
		if m != "invite" || name != nil {
			t.Fatalf("%q: the invite is not stored: name %v membership %q", c.in, name, m)
		}
		if got := deref(invite); got != c.want {
			t.Errorf("%q: room_invites = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestSync_InviteWithoutUsableNameDeletesTheClaim(t *testing.T) {
	r := newRig(t)
	r.f.AddRoom(roomA, []fakesynapse.Event{fakesynapse.State("m.room.name", "", alice, map[string]any{"name": "First"})},
		map[string]string{alice: "Alice"})
	r.f.Invite(roomA, alice)
	r.once()
	r.f.SetState(roomA, "m.room.name", "", map[string]any{"name": "\u0000\u202e"})
	r.f.Invite(roomA, alice)
	r.once()
	if _, claim, m := inviteNames(t, r); m != "invite" || claim != nil {
		t.Errorf("claim %v membership %s, want none", claim, m)
	}
}

func TestSync_InviteNameClearedOnLeaveAndReinviteTakesNoNameFromTheInviter(t *testing.T) {
	r := newRig(t)
	r.f.AddRoom(roomA, []fakesynapse.Event{fakesynapse.State("m.room.name", "", alice, map[string]any{"name": "First"})},
		map[string]string{alice: "Alice"})
	r.f.Invite(roomA, alice)
	r.once()
	r.f.SetMember(roomA, bot, "leave", "")
	r.once()
	name, invite, m := inviteNames(t, r)
	if m != "leave" || name != nil || invite != nil {
		t.Fatalf("after leave: name %v room_invites %v membership %s", name, invite, m)
	}
	r.f.SetState(roomA, "m.room.name", "", map[string]any{"name": "Second"})
	r.f.Invite(roomA, alice)
	r.once()
	name, invite, m = inviteNames(t, r)
	if m != "invite" || name != nil || deref(invite) != "Second" {
		t.Fatalf("after re-invite: name %v room_invites %v membership %s", name, invite, m)
	}
	// a room whose own name is known keeps it when an invite comes again
	if _, err := r.db.Exec(t.Context(), "UPDATE rooms SET name = 'Known' WHERE room_id = $1", roomA); err != nil {
		t.Fatal(err)
	}
	r.f.Invite(roomA, alice)
	r.once()
	if name, _, _ = inviteNames(t, r); name == nil || *name != "Known" {
		t.Errorf("name = %v, want Known kept", name)
	}
}

func TestSync_UnapprovedInviteStaysPendingAndJoinIsRetried(t *testing.T) {
	r := newRig(t)
	r.f.AddRoom(roomA, nil, map[string]string{alice: "Alice"})
	r.f.Invite(roomA, alice)
	r.once()
	if r.f.Membership(roomA, bot) != "invite" {
		t.Fatal("joined an unapproved invite")
	}
	r.in.join[roomA] = true
	r.f.FailNext("/join/", 500, 0)
	r.s.c.mx.DefaultHTTPRetries = 0
	r.once()
	if r.f.Membership(roomA, bot) != "invite" {
		t.Fatal("join did not fail")
	}
	r.once()
	if r.f.Membership(roomA, bot) != "join" {
		t.Error("failed join was not retried")
	}
}

func TestSync_Decisions(t *testing.T) {
	r := newRig(t, roomA)
	r.start(roomA)
	r.in.deny["@evil:example.com"] = true
	r.f.Post(roomA, alice, text("allowed"))
	r.f.Post(roomA, "@evil:example.com", text("secret"))
	r.f.Post(roomA, bridge, text("from the bridge"))
	r.f.PostWithTxn(roomA, bot, "kmc-1", text("ours"))
	r.f.Post(roomA, alice, text(strings.Repeat("x", 150)))
	r.once()
	got := r.query("SELECT status || ':' || COALESCE(reason, '') FROM inbound ORDER BY id")
	if !slices.Equal(got, []string{"new:", "ignored:denied: user", "new:"}) {
		t.Errorf("rows = %v", got)
	}
	long := r.query("SELECT body FROM inbound ORDER BY id DESC LIMIT 1")[0]
	if want := strings.Repeat("x", 100) + " [truncated]"; long != want {
		t.Errorf("long body = %q", long)
	}
	if r.query("SELECT COALESCE(body, '<null>') || COALESCE(raw::text, '<null>') FROM inbound WHERE reason = 'denied: user'")[0] != "<null><null>" {
		t.Error("a denied message kept its text")
	}
	select {
	case <-r.w:
	default:
		t.Error("the wake was not rung")
	}
	if !slices.Equal(r.met.inbound, []string{"new:", "ignored:denied: user", "new:"}) || r.met.synced != 2 {
		t.Errorf("metrics = %+v", r.met)
	}
}

func TestSync_EncryptedInfrastructureUnsupported(t *testing.T) {
	r := newRig(t, roomA, roomB)
	r.start(roomA)
	r.f.AddRoom(roomB, []fakesynapse.Event{fakesynapse.State("m.bridge", "x", bridge, map[string]any{"com.beeper.room_type.v2": "space"})},
		map[string]string{bot: "Bot", alice: "Alice"})
	r.once()
	r.f.Encrypt(roomA)
	r.once()
	r.f.Post(roomA, alice, text("cipher"))
	r.f.Post(roomB, alice, text("space"))
	r.once()
	for _, reason := range []string{policy.RoomEncrypted, policy.RoomInfrastructure} {
		got := r.query("SELECT COALESCE(body, '<null>') || COALESCE(raw::text, '<null>') FROM inbound WHERE reason = $1", reason)
		if !slices.Equal(got, []string{"<null><null>"}) {
			t.Errorf("%s rows = %v", reason, got)
		}
	}
	r.f.Post(roomA, alice, map[string]any{"msgtype": "m.location", "body": "here", "geo_uri": "geo:1,2"})
	r.once()
	if got := r.query("SELECT reason FROM inbound WHERE reason = $1", store.ReasonUnsupportedContent); len(got) != 1 {
		t.Errorf("unsupported rows = %v", got)
	}
}

// TestSync_WithheldBodyHasNoRaw is the sync half: a row whose reason withholds its body keeps no
// raw event, which the schema would refuse.
func TestSync_WithheldBodyHasNoRaw(t *testing.T) {
	r := newRig(t, roomA)
	r.start(roomA)
	r.in.deny[alice] = true
	r.f.Post(roomA, alice, map[string]any{"msgtype": "m.image", "body": "a.png", "url": "mxc://example.com/a", "info": map[string]any{"mimetype": "image/png"}})
	r.once()
	got := r.query("SELECT reason || '/' || COALESCE(body, 'nobody') || '/' || COALESCE(raw::text, 'noraw') || '/' || COALESCE(media_url, 'nomedia') FROM inbound")
	if !slices.Equal(got, []string{"denied: user/nobody/noraw/nomedia"}) {
		t.Errorf("rows = %v", got)
	}
	// A refusal that keeps the text keeps the raw event with it.
	r.in.deny[alice] = false
	r.in.allow[roomA] = false
	r.f.Post(roomA, alice, text("kept"))
	r.once()
	if got := r.query("SELECT body || '/' || (raw IS NOT NULL)::text FROM inbound WHERE reason = 'not_allowed'"); !slices.Equal(got, []string{"kept/true"}) {
		t.Errorf("not_allowed rows = %v", got)
	}
}

func TestSync_MessageAndPositionInOneTx(t *testing.T) {
	r := newRig(t, roomA)
	r.start(roomA)
	r.f.Post(roomA, alice, text("once"))
	before, _ := store.GetSyncState(t.Context(), r.db)
	restore := crash.Set(func(name string) {
		if name == "after-sync-store" {
			panic("crash")
		}
	})
	func() {
		defer func() {
			if recover() == nil {
				t.Error("the crash point did not fire")
			}
		}()
		_ = r.s.Once(t.Context())
	}()
	restore()
	after, _ := store.GetSyncState(t.Context(), r.db)
	if *after.NextBatch != *before.NextBatch {
		t.Errorf("position moved from %s to %s without the commit", *before.NextBatch, *after.NextBatch)
	}
	if got := r.bodies(); len(got) != 0 {
		t.Fatalf("message stored without the commit: %v", got)
	}
	// A new process takes the same response again and stores it once.
	r.s = NewSyncer(r.s.c, r.db, r.in, r.w, r.met)
	r.once()
	r.once()
	if got := r.bodies(); !slices.Equal(got, []string{"once"}) {
		t.Errorf("bodies = %v", got)
	}
}

func TestSync_TokenRefusedEndsProcess(t *testing.T) {
	r := newRig(t, roomA)
	r.start(roomA)
	r.f.RevokeToken()
	err := r.s.Run(t.Context())
	if !errors.Is(err, contract.ErrMatrixAuth) {
		t.Fatalf("Run = %v, want ErrMatrixAuth", err)
	}
	if !strings.Contains(r.log.String(), "matrix token refused") {
		t.Errorf("log = %s", r.log)
	}
	if strings.Contains(r.log.String(), r.f.Token) {
		t.Error("the token is in the log")
	}
}

func TestSync_ServerErrorBacksOff(t *testing.T) {
	r := newRig(t, roomA)
	r.start(roomA)
	for range 8 {
		r.f.FailNext("/sync", 500, 0)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls := 0
	r.s.m = cancelOnSync{r.met, cancel}
	r.s.sleep = func(_ context.Context, d time.Duration) error {
		r.slp = append(r.slp, d)
		calls++
		if calls == 8 {
			r.f.Post(roomA, alice, text("after"))
		}
		return nil
	}
	if err := r.s.Run(ctx); err != nil {
		t.Fatal(err)
	}
	want := []time.Duration{1, 2, 4, 8, 16, 32, 60, 60}
	for i := range want {
		want[i] *= time.Second
	}
	if len(r.slp) < 8 || !slices.Equal(r.slp[:8], want) {
		t.Errorf("delays = %v, want %v", r.slp, want)
	}
	if got := r.bodies(); !slices.Equal(got, []string{"after"}) {
		t.Errorf("bodies = %v", got)
	}
}

func TestSync_ReactionsAreNotRequested(t *testing.T) {
	r := newRig(t, roomA)
	r.start(roomA)
	filters := r.f.Filters()
	if len(filters) != 1 {
		t.Fatalf("filters = %v", filters)
	}
	if strings.Contains(filters[0], "m.reaction") {
		t.Errorf("filter asks for reactions: %s", filters[0])
	}
	for _, want := range []string{"m.room.message", "m.sticker", "m.room.redaction", "m.room.member"} {
		if !strings.Contains(filters[0], want) {
			t.Errorf("filter lacks %s", want)
		}
	}
	r.f.AddRoom(roomB, nil, map[string]string{bot: "Bot", alice: "Alice"})
	r.f.PostType(roomB, alice, "m.reaction", map[string]any{"m.relates_to": map[string]any{"rel_type": "m.annotation", "event_id": "$x", "key": "x"}}, 0)
	r.once()
	if r.s.filterID == "" {
		t.Fatal("no filter id")
	}
	if got := r.query("SELECT filter_id FROM sync_state"); !slices.Equal(got, []string{r.s.filterID}) {
		t.Errorf("stored filter = %v", got)
	}
}

func TestSync_LostFilterIsRecreatedAndStaleReplaced(t *testing.T) {
	r := newRig(t, roomA)
	r.start(roomA)
	// A new process finds its filter gone (a new server) and makes another one.
	r.f.FailNext("/filter/", 404, 0)
	r.s = NewSyncer(r.s.c, r.db, r.in, r.w, r.met)
	r.once()
	if n := len(r.f.Filters()); n != 2 {
		t.Errorf("filters = %d, want 2", n)
	}
	// A stored filter that differs from ours is replaced.
	exec(t, r, "UPDATE sync_state SET filter_id = '0'")
	r.f.FailNext("/never/", 500, 0)
	r.s = NewSyncer(r.s.c, r.db, r.in, r.w, r.met)
	r.once()
	if n := len(r.f.Filters()); n != 2 {
		t.Errorf("the current filter was replaced: %d filters", n)
	}
	exec(t, r, "UPDATE sync_state SET filter_id = '1'")
	r.s = NewSyncer(r.s.c, r.db, r.in, r.w, r.met)
	r.once()
	if n := len(r.f.Filters()); n != 2 {
		t.Errorf("filters = %d", n)
	}
}

func exec(t *testing.T, r *rig, sql string) {
	t.Helper()
	if _, err := r.db.Exec(t.Context(), sql); err != nil {
		t.Fatal(err)
	}
}

func TestSync_PreJoinHistoryDoesNotCount(t *testing.T) {
	r := newRig(t, roomA)
	r.f.AddRoom(roomA, nil, map[string]string{alice: "Alice"})
	r.f.Post(roomA, alice, text("before"))
	r.f.Invite(roomA, alice)
	r.once()
	r.in.join[roomA] = true
	r.once()
	r.f.Post(roomA, alice, text("after"))
	r.once()
	r.once()
	if got := r.bodies(); !slices.Equal(got, []string{"after"}) {
		t.Errorf("bodies = %v", got)
	}
}

func TestSync_LimitedTimelineIsBackfilled(t *testing.T) {
	r := newRig(t, roomA)
	r.start(roomA)
	r.f.LimitTimeline(2)
	for _, b := range []string{"m1", "m2", "m3", "m4", "m5"} {
		r.f.Post(roomA, alice, text(b))
	}
	r.once()
	got := r.bodies()
	if !slices.Equal(got, []string{"m1", "m2", "m3", "m4", "m5"}) {
		t.Errorf("bodies = %v, want every message once, oldest first", got)
	}
	if !strings.Contains(r.log.String(), "limited") && strings.Contains(r.log.String(), "backfill stopped") {
		t.Errorf("unexpected warn: %s", r.log)
	}
}

func TestSync_BackfillStopsAtKnownEventAndCap(t *testing.T) {
	r := newRig(t, roomA)
	r.start(roomA)
	r.f.Post(roomA, alice, text("seen"))
	r.once()
	r.f.LimitTimeline(1)
	for _, b := range []string{"n1", "n2", "n3"} {
		r.f.Post(roomA, alice, text(b))
	}
	r.once()
	if got := r.bodies(); !slices.Equal(got, []string{"seen", "n1", "n2", "n3"}) {
		t.Errorf("bodies = %v", got)
	}
	// With a cap of 2 only the newest events are read, and the warn names the room.
	r.s.cfg.BackfillMaxEvents = 2
	r.s.backfillPage = 1
	for _, b := range []string{"c1", "c2", "c3", "c4", "c5"} {
		r.f.Post(roomA, alice, text(b))
	}
	r.once()
	got := r.bodies()
	if !slices.Equal(got[4:], []string{"c3", "c4", "c5"}) {
		t.Errorf("capped bodies = %v", got[4:])
	}
	if !strings.Contains(r.log.String(), "backfill stopped") || !strings.Contains(r.log.String(), roomA) {
		t.Errorf("log = %s", r.log)
	}
}

func TestSync_BackfillPastEmptyPage(t *testing.T) {
	r := newRig(t, roomA)
	r.start(roomA)
	r.f.LimitTimeline(1)
	r.f.Post(roomA, alice, text("p1"))
	r.f.Post(roomA, alice, text("p2"))
	r.f.Post(roomA, alice, text("p3"))
	r.f.EmptyPageNext()
	r.once()
	if got := r.bodies(); !slices.Equal(got, []string{"p1", "p2", "p3"}) {
		t.Errorf("bodies = %v", got)
	}
}

func TestSync_StickerBackfilled(t *testing.T) {
	r := newRig(t, roomA)
	r.start(roomA)
	r.f.LimitTimeline(1)
	r.f.PostType(roomA, alice, "m.sticker", map[string]any{"body": "wave", "url": "mxc://example.com/s", "info": map[string]any{"mimetype": "image/png"}}, 0)
	r.f.Post(roomA, alice, text("after"))
	r.once()
	if got := r.query("SELECT media_kind FROM inbound WHERE media_kind IS NOT NULL"); !slices.Equal(got, []string{"sticker"}) {
		t.Errorf("sticker rows = %v", got)
	}
}

func TestSync_CanonicalAliasVerified(t *testing.T) {
	r := newRig(t, roomA, roomB)
	r.f.AddAlias("#team:example.com", roomA)
	r.f.AddRoom(roomA, []fakesynapse.Event{fakesynapse.State("m.room.canonical_alias", "", alice, map[string]any{"alias": "#team:example.com"})}, map[string]string{bot: "Bot", alice: "Alice"})
	r.f.AddRoom(roomB, []fakesynapse.Event{fakesynapse.State("m.room.canonical_alias", "", alice, map[string]any{"alias": "#team:example.com"})}, map[string]string{bot: "Bot", alice: "Alice"})
	r.once()
	a, _ := store.RoomByID(t.Context(), r.db, roomA)
	b, _ := store.RoomByID(t.Context(), r.db, roomB)
	if a.Alias == nil || *a.Alias != "#team:example.com" {
		t.Errorf("verified alias = %v", a.Alias)
	}
	if b.Alias != nil {
		t.Errorf("a room claimed another room's alias: %v", *b.Alias)
	}
	if strings.Count(r.log.String(), "unverified canonical alias") != 1 {
		t.Errorf("log = %s", r.log)
	}
}

func TestSync_AliasTransportErrorKeepsStoredAlias(t *testing.T) {
	r := newRig(t, roomA)
	r.f.AddAlias("#team:example.com", roomA)
	r.f.AddRoom(roomA, []fakesynapse.Event{fakesynapse.State("m.room.canonical_alias", "", alice, map[string]any{"alias": "#team:example.com"})}, map[string]string{bot: "Bot", alice: "Alice"})
	r.once()
	r.s.c.mx.DefaultHTTPRetries = 0
	r.f.FailNext("/directory/", 500, 0)
	r.f.SetState(roomA, "m.room.name", "", map[string]any{"name": "Renamed"})
	r.once()
	a, _ := store.RoomByID(t.Context(), r.db, roomA)
	if a.Alias == nil || *a.Alias != "#team:example.com" || *a.Name != "Renamed" {
		t.Errorf("room = %+v", a)
	}
	if !r.s.aliasPending[roomA] {
		t.Error("the check is not pending")
	}
	r.f.SetState(roomA, "m.room.name", "", map[string]any{"name": "Again"})
	r.once()
	if r.s.aliasPending[roomA] {
		t.Error("the check stayed pending")
	}
}

func TestSync_ForeignGhostFacebookID(t *testing.T) {
	r := newRig(t, roomA)
	r.s.cfg.PuppetPattern = nil
	r.f.AddRoom(roomA, nil, map[string]string{bot: "Bot", "@facebook_1:example.com": "Own", "@facebook_2:evil.example": "Evil"})
	r.once()
	got := r.query("SELECT user_id || '=' || COALESCE(facebook_id, '-') FROM users ORDER BY user_id")
	if !slices.Contains(got, "@facebook_2:evil.example=-") {
		t.Errorf("users = %v", got)
	}
}

func TestSync_MediaStoredAndAnonymized(t *testing.T) {
	r := newRig(t, roomA, roomB)
	r.start(roomA)
	r.f.AddRoom(roomB, nil, map[string]string{bot: "Bot", alice: "Alice"})
	r.once()
	exec(t, r, "INSERT INTO room_settings (room_id, anonymize_names) VALUES ('"+roomB+"', true)")
	img := map[string]any{"msgtype": "m.image", "body": "IMG.jpg", "url": "mxc://example.com/i",
		"info": map[string]any{"mimetype": "image/jpeg", "size": 12, "w": 3, "h": 4}}
	r.f.Post(roomA, alice, img)
	r.f.Post(roomB, alice, img)
	r.once()
	got := r.query("SELECT room_id || '/' || media_kind || '/' || media_mime || '/' || media_size || '/' || COALESCE(media_name, 'noname') FROM inbound ORDER BY id")
	if !slices.Equal(got, []string{roomA + "/image/image/jpeg/12/IMG.jpg", roomB + "/image/image/jpeg/12/noname"}) {
		t.Errorf("media = %v", got)
	}
}

func TestSync_ReplyEditRedaction(t *testing.T) {
	r := newRig(t, roomA)
	r.start(roomA)
	first := r.f.Post(roomA, alice, text("one"))
	reply := r.f.Post(roomA, alice, map[string]any{"msgtype": "m.text", "body": "> <@a> one\n\nreply",
		"m.relates_to": map[string]any{"m.in_reply_to": map[string]any{"event_id": first}}})
	r.f.Edit(roomA, alice, first, "one edited")
	r.f.Edit(roomA, "@mallory:example.com", reply, "hijacked")
	r.once()
	got := r.query("SELECT body || '/' || COALESCE(reply_to_event_id, '-') FROM inbound ORDER BY id")
	if !slices.Equal(got, []string{"one edited/-", "reply/" + first}) {
		t.Errorf("rows = %v", got)
	}
	r.f.Redact(roomA, first, alice)
	r.once()
	if got := r.query("SELECT status || '/' || redacted::text || '/' || COALESCE(body, 'nobody') FROM inbound WHERE event_id = $1", first); !slices.Equal(got, []string{"ignored/true/nobody"}) {
		t.Errorf("redacted row = %v", got)
	}
}

func TestSync_ForeignPostIsCounted(t *testing.T) {
	r := newRig(t, roomA, roomB)
	r.start(roomA)
	r.f.AddRoom(roomB, nil, map[string]string{bot: "Bot", alice: "Alice"})
	r.once()
	r.in.paused[roomB] = true
	// Somebody else's device, an allowed room: counts.
	r.f.PostWithTxn(roomA, bot, "m1234.web", text("typed by a person"))
	// Ours by transaction id: does not count.
	r.f.PostWithTxn(roomA, bot, "kmc-77", text("ours"))
	// A paused room: does not count.
	r.f.PostWithTxn(roomB, bot, "m99", text("paused"))
	r.once()
	if r.met.foreign != 1 {
		t.Fatalf("foreign = %d, want 1", r.met.foreign)
	}
	if got := r.bodies(); len(got) != 0 {
		t.Errorf("the bot's own posts were stored: %v", got)
	}
	// Without a transaction id: ours when an outbound row has the event id.
	known := r.f.Post(roomA, bot, text("sent by the outbox, another device sees no txn"))
	r.f.Post(roomA, bot, text("unknown"))
	exec(t, r, "INSERT INTO outbound (room_id, kind, body, txn_id, event_id, status) VALUES ('"+roomA+"', 'agent', 'x', 'kmc-5', '"+known+"', 'sent')")
	r.once()
	if r.met.foreign != 2 {
		t.Errorf("foreign = %d, want 2", r.met.foreign)
	}
}

type cancelOnSync struct {
	*metrics
	cancel func()
}

func (c cancelOnSync) Synced(at time.Time) { c.metrics.Synced(at); c.cancel() }

// TestSync_DecideRunsOncePerEvent: an event that is stored already (the same response taken
// again, or a backfill that overlaps) does not reach the policy again.
func TestSync_DecideRunsOncePerEvent(t *testing.T) {
	r := newRig(t, roomA)
	r.start(roomA)
	id := r.f.Post(roomA, alice, text("once"))
	r.once()
	if len(r.in.seen) != 1 {
		t.Fatalf("Decide calls = %d, want 1", len(r.in.seen))
	}
	// The same event again, as a response that was applied twice would bring it.
	raw := r.f.Events(roomA)
	var ev fakesynapse.Event
	for _, e := range raw {
		if e.EventID == id {
			ev = e
		}
	}
	b, _ := json.Marshal(ev)
	err := store.InTx(t.Context(), r.db, func(tx pgx.Tx) error {
		r.s.rooms = map[string]store.Room{}
		e, _ := decodeEvent(b)
		return r.s.applyEvent(t.Context(), tx, roomA, e)
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.in.seen) != 1 || len(r.bodies()) != 1 {
		t.Errorf("Decide calls = %d, rows = %d, want 1 and 1", len(r.in.seen), len(r.bodies()))
	}
}

// TestSync_RealIntake runs the sync loop with the real policy.Intake instead of the fake.
func TestSync_RealIntake(t *testing.T) {
	r := newRig(t)
	cfg := policy.NewIntake(config.Policy{
		Identity:           r.s.cfg.Identity,
		RoomPolicy:         config.RoomPolicy{DefaultPolicy: "deny", GroupTrigger: "mention"},
		MaxQueuedPerRoom:   20,
		MediaMentionWindow: 120 * time.Second,
	})
	r.s.in = cfg
	r.f.AddRoom(roomA, nil, map[string]string{bot: "Bot", alice: "Alice", "@mallory:example.com": "Mallory"})
	r.f.AddRoom(roomB, nil, map[string]string{bot: "Bot", alice: "Alice"})
	r.once()
	rule(t, r, "allow", "room", roomA)
	rule(t, r, "allow", "room", roomB)
	rule(t, r, "deny", "user", "@mallory:example.com")
	exec(t, r, "INSERT INTO room_settings (room_id, trigger) VALUES ('"+roomA+"', 'all')")
	exec(t, r, "INSERT INTO room_settings (room_id, paused, trigger) VALUES ('"+roomB+"', true, 'all')")
	r.f.Post(roomA, alice, text("hello"))
	r.f.Post(roomA, "@mallory:example.com", text("secret"))
	r.f.Post(roomB, alice, text("while paused"))
	r.once()
	got := r.query("SELECT room_id || '/' || sender || '/' || status || '/' || COALESCE(reason, '') || '/' || COALESCE(body, '<null>') FROM inbound ORDER BY id")
	want := []string{
		roomA + "/" + alice + "/new//hello",
		roomA + "/@mallory:example.com/ignored/denied: user/<null>",
		roomB + "/" + alice + "/ignored/paused/while paused",
	}
	if !slices.Equal(got, want) {
		t.Errorf("rows = %v\nwant %v", got, want)
	}
}

// TestSync_RealIntakePromotesPictureOnce: a picture before a mention joins it, once.
func TestSync_RealIntakePromotesPictureOnce(t *testing.T) {
	r := newRig(t)
	r.s.in = policy.NewIntake(config.Policy{
		Identity:           r.s.cfg.Identity,
		RoomPolicy:         config.RoomPolicy{DefaultPolicy: "deny", GroupTrigger: "mention"},
		MaxQueuedPerRoom:   20,
		MediaMentionWindow: 120 * time.Second,
	})
	r.f.AddRoom(roomA, []fakesynapse.Event{fakesynapse.State("m.bridge", "x", bridge, map[string]any{"com.beeper.room_type.v2": "group"})},
		map[string]string{bot: "Bot", alice: "Alice", "@carol:example.com": "Carol"})
	r.once()
	rule(t, r, "allow", "room", roomA)
	r.f.Post(roomA, alice, map[string]any{"msgtype": "m.image", "body": "p.png", "url": "mxc://example.com/p", "info": map[string]any{"mimetype": "image/png"}})
	r.f.Post(roomA, alice, map[string]any{"msgtype": "m.text", "body": "hi", "m.mentions": map[string]any{"user_ids": []string{bot}}})
	r.once()
	r.once() // the same response must not promote again
	got := r.query("SELECT COALESCE(media_kind, 'text') || '/' || status FROM inbound ORDER BY id")
	if !slices.Equal(got, []string{"image/new", "text/new"}) {
		t.Errorf("rows = %v", got)
	}
	if n := r.query("SELECT count(*)::text FROM inbound"); n[0] != "2" {
		t.Errorf("rows = %v", n)
	}
}

func rule(t *testing.T, r *rig, list, kind, value string) {
	t.Helper()
	v, err := policy.ValidateRule(list, kind, value)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddRule(t.Context(), r.db, store.AccessRule{List: v.List, Kind: v.Kind, Value: v.Value}); err != nil {
		t.Fatal(err)
	}
}

func realPolicy(r *rig, mod ...func(*config.Policy)) {
	cfg := config.Policy{
		Identity:           r.s.cfg.Identity,
		RoomPolicy:         config.RoomPolicy{DefaultPolicy: "deny", GroupTrigger: "mention"},
		MaxQueuedPerRoom:   20,
		MediaMentionWindow: 120 * time.Second,
	}
	cfg.PuppetPattern = regexp.MustCompile(`^@facebook_(?P<id>[0-9]+):`)
	for _, m := range mod {
		m(&cfg)
	}
	r.s.in = policy.NewIntake(cfg)
}

// TestSync_ForeignPostInRoomAllowedThroughAPerson: R31, the room is allowed by a user rule or a
// Facebook rule, not by a room rule, and the bot works there all the same.
func TestSync_ForeignPostInRoomAllowedThroughAPerson(t *testing.T) {
	for name, tc := range map[string]struct{ kind, value string }{
		"user rule":     {"user", alice},
		"facebook rule": {"facebook", "1"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			realPolicy(r)
			person := alice
			if tc.kind == "facebook" {
				person = "@facebook_1:example.com"
			}
			r.f.AddRoom(roomA, []fakesynapse.Event{fakesynapse.State("m.bridge", "x", bridge, map[string]any{"com.beeper.room_type.v2": "dm"})},
				map[string]string{bot: "Bot", person: "Person"})
			r.once()
			r.f.PostWithTxn(roomA, bot, "m1.web", text("typed by a person"))
			r.once()
			if r.met.foreign != 0 {
				t.Fatalf("counted in a room that nobody allowed: %d", r.met.foreign)
			}
			rule(t, r, "allow", tc.kind, tc.value)
			r.f.PostWithTxn(roomA, bot, "m2.web", text("typed by a person"))
			r.once()
			if r.met.foreign != 1 {
				t.Errorf("foreign = %d, want 1", r.met.foreign)
			}
		})
	}
}

// TestSync_ForeignPostLostAnswerIsOurs: an outbound row that was tried and has no event id yet
// means a message without a transaction id may be our own send whose answer was lost.
func TestSync_ForeignPostLostAnswerIsOurs(t *testing.T) {
	r := newRig(t, roomA)
	r.start(roomA)
	exec(t, r, "INSERT INTO outbound (room_id, kind, body, txn_id, status, first_try_at) VALUES ('"+roomA+"', 'agent', 'x', 'kmc-lost', 'pending', now())")
	r.f.Post(roomA, bot, text("our send, answer lost"))
	r.once()
	if r.met.foreign != 0 {
		t.Errorf("foreign = %d, want 0", r.met.foreign)
	}
	exec(t, r, "UPDATE outbound SET first_try_at = NULL")
	r.f.Post(roomA, bot, text("a person"))
	r.once()
	if r.met.foreign != 1 {
		t.Errorf("foreign = %d, want 1 without an attempted row", r.met.foreign)
	}
}

func TestSync_EmptyNextBatchChangesNothing(t *testing.T) {
	r := newRig(t, roomA)
	r.start(roomA)
	before, _ := store.GetSyncState(t.Context(), r.db)
	r.f.Post(roomA, alice, text("x"))
	r.f.EmptyNextBatchOnce()
	err := r.s.Once(t.Context())
	var u *contract.Unavailable
	if !errors.As(err, &u) {
		t.Fatalf("Once = %v, want Unavailable", err)
	}
	after, _ := store.GetSyncState(t.Context(), r.db)
	if *after.NextBatch != *before.NextBatch || len(r.bodies()) != 0 {
		t.Errorf("state changed: %v %v", *after.NextBatch, r.bodies())
	}
	r.once()
	if got := r.bodies(); !slices.Equal(got, []string{"x"}) {
		t.Errorf("bodies = %v", got)
	}
}

// TestSync_ForeignPostFailedRowDoesNotSwitchCheckOff: only a row that can still be sent hides a
// message without transaction id; one that was refused for good does not.
func TestSync_ForeignPostFailedRowDoesNotSwitchCheckOff(t *testing.T) {
	r := newRig(t, roomA)
	r.start(roomA)
	exec(t, r, "INSERT INTO outbound (room_id, kind, body, txn_id, status, first_try_at) VALUES ('"+roomA+"', 'agent', 'x', 'kmc-dead', 'failed', now())")
	r.f.Post(roomA, bot, text("a person"))
	r.once()
	if r.met.foreign != 1 {
		t.Errorf("foreign = %d, want 1", r.met.foreign)
	}
}

// TestSync_ForeignPostCountedAfterCommit: a crash before the commit does not count; the replay does, once.
func TestSync_ForeignPostCountedAfterCommit(t *testing.T) {
	r := newRig(t, roomA)
	r.start(roomA)
	r.f.PostWithTxn(roomA, bot, "m5.web", text("a person"))
	restore := crash.Set(func(name string) {
		if name == "after-sync-store" {
			panic("crash")
		}
	})
	func() {
		defer func() { _ = recover() }()
		_ = r.s.Once(t.Context())
	}()
	restore()
	if r.met.foreign != 0 || strings.Contains(r.log.String(), "somebody else") {
		t.Fatalf("counted before the commit: %d", r.met.foreign)
	}
	r.once()
	if r.met.foreign != 1 {
		t.Errorf("foreign = %d, want 1", r.met.foreign)
	}
}

// An invite to a room the bot opened for an approved request is joined without an allow rule;
// a request that is rejected, failed or not yet decided does not make its room joinable.
func TestSync_InviteToOwnRoomIsJoined(t *testing.T) {
	for _, c := range []struct {
		status string
		joined bool
	}{{"done", true}, {"working", true}, {"rejected", false}, {"failed", false}, {"confirmed", false}, {"", false}} {
		r := newRig(t)
		if c.status != "" {
			if _, err := r.db.Exec(t.Context(), "INSERT INTO room_requests (action, status, target_kind, target, room_id) VALUES ('open', $1, 'facebook', '100', $2)", c.status, roomA); err != nil {
				t.Fatal(err)
			}
		}
		r.f.AddRoom(roomA, nil, map[string]string{alice: "Alice"})
		r.f.Invite(roomA, alice) // the invite arrives after the request
		r.once()
		if got := r.f.Membership(roomA, bot) == "join"; got != c.joined {
			t.Errorf("request %q: joined = %v, want %v", c.status, got, c.joined)
		}
	}
}

// Parity R6: messages of the bot itself, of its other identities and of the bridge bots are
// skipped: nothing is stored, nothing is decided, and no foreign post is counted for them.
func TestSync_OwnSelfAndBridgeBotMessagesAreSkipped(t *testing.T) {
	const ghost = "@facebook_999:example.com"
	r := newRig(t, roomA)
	r.s.cfg.SelfIdentities = []string{ghost}
	r.f.AddRoom(roomA, nil, map[string]string{bot: "Bot", alice: "Alice", bridge: "bridge", ghost: "Bot ghost"})
	r.once()
	r.f.PostWithTxn(roomA, bot, "kmc-1", text("own post"))
	r.f.Post(roomA, ghost, text("bridged copy of the bot's post"))
	r.f.Post(roomA, bridge, text("notice of the bridge bot"))
	kept := r.f.Post(roomA, alice, text("from a person"))
	r.once()
	if got := r.query("SELECT event_id || '/' || body FROM inbound"); !slices.Equal(got, []string{kept + "/from a person"}) {
		t.Errorf("stored = %v, want only the person's message", got)
	}
	r.in.mu.Lock()
	seen := len(r.in.seen)
	r.in.mu.Unlock()
	if seen != 1 {
		t.Errorf("intake saw %d messages, want 1", seen)
	}
	if r.met.foreign != 0 {
		t.Errorf("foreign = %d, want 0", r.met.foreign)
	}
}
