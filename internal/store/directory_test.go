package store_test

import (
	"errors"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store/storetest"
)

var puppet = regexp.MustCompile(`^@facebook_([0-9]+):example\.org$`)

func fb(userID string) string {
	if m := puppet.FindStringSubmatch(userID); m != nil {
		return m[1]
	}
	return ""
}

func dmInfo() *store.RoomInfo {
	return &store.RoomInfo{Kind: "dm", Name: "Alice", MemberCount: 2}
}

func TestUpsertRoom_Idempotent(t *testing.T) {
	ctx, db := t.Context(), storetest.New(t)
	if err := store.UpsertRoom(ctx, db, store.RoomUpsert{RoomID: "!a:x", Membership: "invite", Inviter: "@bob:x", At: t0}); err != nil {
		t.Fatal(err)
	}
	info := store.RoomInfo{Kind: "group", Name: "Team", Alias: "#t:x", Encrypted: true, MessageRequest: true, MemberCount: 3}
	if err := store.UpsertRoom(ctx, db, store.RoomUpsert{RoomID: "!a:x", Membership: "join", Info: &info, At: t0.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if n := scalar[int](t, db, "SELECT count(*) FROM rooms"); n != 1 {
		t.Fatalf("%d rooms", n)
	}
	r, err := store.RoomByID(ctx, db, "!a:x")
	if err != nil {
		t.Fatal(err)
	}
	if r.Membership != "join" || *r.Inviter != "@bob:x" || *r.Kind != "group" || *r.Name != "Team" || *r.Alias != "#t:x" ||
		!r.Encrypted || !r.MessageRequest || r.MemberCount != 3 {
		t.Errorf("room = %+v", r)
	}
	if !r.DiscoveredAt.Equal(t0) || !r.UpdatedAt.Equal(t0.Add(time.Hour)) {
		t.Errorf("discovered %v updated %v", r.DiscoveredAt, r.UpdatedAt)
	}
	// A write without info keeps what the state said.
	if err := store.UpsertRoom(ctx, db, store.RoomUpsert{RoomID: "!a:x", Membership: "join", At: t0.Add(2 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	r, _ = store.RoomByID(ctx, db, "!a:x")
	if *r.Name != "Team" || *r.Alias != "#t:x" || !r.Encrypted {
		t.Errorf("a write without info changed the room: %+v", r)
	}
	if _, err := store.RoomByID(ctx, db, "!none:x"); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("unknown room: %v, want pgx.ErrNoRows", err)
	}
}

func TestUpsertMembers(t *testing.T) {
	ctx, db := t.Context(), storetest.New(t)
	_ = store.UpsertRoom(ctx, db, store.RoomUpsert{RoomID: "!a:x", Membership: "join", At: t0})
	alice, bot := "@facebook_111:example.org", "@bot:example.org"
	err := store.UpsertMembers(ctx, db, "!a:x", map[string]store.MemberState{
		alice: {"Alice", "join"}, bot: {"", "join"}, "@gone:x": {"Gone", "leave"},
	}, fb, t0)
	if err != nil {
		t.Fatal(err)
	}
	if n := scalar[int](t, db, "SELECT member_count FROM rooms"); n != 2 {
		t.Errorf("member_count = %d, want 2", n)
	}
	if got := scalar[string](t, db, "SELECT facebook_id FROM users WHERE user_id = $1", alice); got != "111" {
		t.Errorf("facebook_id = %q", got)
	}
	if got := scalar[*string](t, db, "SELECT facebook_id FROM users WHERE user_id = $1", bot); got != nil {
		t.Errorf("a bot has the Facebook id %q", *got)
	}
	if got := scalar[*string](t, db, "SELECT display_name FROM users WHERE user_id = $1", bot); got != nil {
		t.Errorf("an empty display name is stored as %q", *got)
	}
	err = store.UpsertMembers(ctx, db, "!a:x", map[string]store.MemberState{
		alice: {"Alice B", "join"}, "@gone:x": {"Gone", "leave"},
	}, fb, t0.Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if got := scalar[string](t, db, "SELECT display_name FROM users WHERE user_id = $1", alice); got != "Alice B" {
		t.Errorf("display_name = %q", got)
	}
	if got := scalar[time.Time](t, db, "SELECT last_seen_at FROM users WHERE user_id = $1", alice); !got.Equal(t0.Add(24 * time.Hour)) {
		t.Errorf("last_seen_at = %v", got)
	}
	if got := scalar[string](t, db, "SELECT display_name FROM room_members WHERE user_id = $1", alice); got != "Alice B" {
		t.Errorf("member display_name = %q", got)
	}
	if n := scalar[int](t, db, "SELECT member_count FROM rooms"); n != 2 {
		t.Errorf("member_count = %d, want 2", n)
	}
	if n := scalar[int](t, db, "SELECT count(*) FROM room_members"); n != 3 {
		t.Errorf("%d members, want 3", n)
	}
	if err := store.SetMembership(ctx, db, "!a:x", "leave", t0); err != nil {
		t.Fatal(err)
	}
	if got := scalar[string](t, db, "SELECT membership FROM rooms"); got != "leave" {
		t.Errorf("membership = %s", got)
	}
}

func TestListRooms_NewestEventFirst(t *testing.T) {
	ctx, db := t.Context(), storetest.New(t)
	for _, id := range []string{"!old:x", "!new:x", "!none:x"} {
		if err := store.UpsertRoom(ctx, db, store.RoomUpsert{RoomID: id, Membership: "join", Info: dmInfo(), At: t0}); err != nil {
			t.Fatal(err)
		}
	}
	_ = store.TouchRoom(ctx, db, "!old:x", t0)
	_ = store.TouchRoom(ctx, db, "!new:x", t0.Add(24*time.Hour))
	rooms, err := store.ListRooms(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, r := range rooms {
		ids = append(ids, r.RoomID)
	}
	if !slices.Equal(ids, []string{"!new:x", "!old:x", "!none:x"}) {
		t.Errorf("order = %v", ids)
	}
}

func TestRoomMembersAndUsers(t *testing.T) {
	ctx, db := t.Context(), storetest.New(t)
	for _, id := range []string{"!a:x", "!b:x"} {
		_ = store.UpsertRoom(ctx, db, store.RoomUpsert{RoomID: id, Membership: "join", Info: dmInfo(), At: t0})
	}
	alice, carol := "@facebook_111:example.org", "@facebook_222:example.org"
	_ = store.UpsertMembers(ctx, db, "!a:x", map[string]store.MemberState{alice: {"Alice", "join"}, carol: {"Carol", "leave"}}, fb, t0)
	_ = store.UpsertMembers(ctx, db, "!b:x", map[string]store.MemberState{alice: {"Alice", "join"}}, fb, t0)
	members, err := store.RoomMembers(ctx, db, "!a:x")
	if err != nil || len(members) != 2 {
		t.Fatalf("RoomMembers = %v, %v", members, err)
	}
	if m := members[0]; m.UserID != alice || *m.DisplayName != "Alice" || *m.FacebookID != "111" || m.Membership != "join" {
		t.Errorf("first member = %+v", m)
	}
	if m := members[1]; m.UserID != carol || *m.FacebookID != "222" || m.Membership != "leave" {
		t.Errorf("second member = %+v", m)
	}
	ids := func(q string, limit int) []string {
		t.Helper()
		users, err := store.ListUsers(ctx, db, q, limit)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, u := range users {
			got = append(got, u.UserID)
		}
		return got
	}
	if got := ids("", 10); !slices.Equal(got, []string{alice, carol}) {
		t.Errorf("all users = %v", got)
	}
	users, _ := store.ListUsers(ctx, db, "", 10)
	if !slices.Equal(users[0].RoomIDs, []string{"!a:x", "!b:x"}) || len(users[1].RoomIDs) != 0 {
		t.Errorf("room ids = %v, %v", users[0].RoomIDs, users[1].RoomIDs)
	}
	for q, want := range map[string][]string{"ALICE": {alice}, "222": {carol}, "facebook_111": {alice}, "zzz": nil} {
		if got := ids(q, 10); !slices.Equal(got, want) {
			t.Errorf("ListUsers(%q) = %v, want %v", q, got, want)
		}
	}
	if got := ids("", 1); len(got) != 1 {
		t.Errorf("limit 1 gave %v", got)
	}
	if got := ids("%", 10); len(got) != 0 {
		t.Errorf("a percent sign matched %v", got)
	}
}

func TestFindUsersByName(t *testing.T) {
	ctx, db := t.Context(), storetest.New(t)
	_ = store.UpsertRoom(ctx, db, store.RoomUpsert{RoomID: "!a:x", Membership: "join", At: t0})
	_ = store.UpsertMembers(ctx, db, "!a:x", map[string]store.MemberState{
		"@facebook_2:example.org": {"Jane Doe", "join"}, "@facebook_1:example.org": {"jane doe", "join"},
		"@facebook_3:example.org": {"Jane Doe Jr", "join"}, "@other:example.org": {"", "join"},
		"@me:example.org": {"Alice", "join"}, "@facebook_5:example.org": {"Alice", "join"},
	}, fb, t0)
	found, err := store.FindUsersByName(ctx, db, "JANE DOE", nil)
	if err != nil || len(found) != 2 || found[0].UserID != "@facebook_1:example.org" || found[1].UserID != "@facebook_2:example.org" {
		t.Fatalf("FindUsersByName = %+v, %v", found, err)
	}
	if *found[0].FacebookID != "1" || *found[0].DisplayName != "jane doe" {
		t.Errorf("first = %+v", found[0])
	}
	for _, name := range []string{"Jane", "Jane_Doe"} {
		if got, _ := store.FindUsersByName(ctx, db, name, nil); len(got) != 0 {
			t.Errorf("%q found %v", name, got)
		}
	}
	got, _ := store.FindUsersByName(ctx, db, "alice", []string{"@me:example.org"})
	if len(got) != 1 || got[0].UserID != "@facebook_5:example.org" {
		t.Errorf("exclude self = %+v", got)
	}
}
