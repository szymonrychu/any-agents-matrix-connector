package tools_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/szymonrychu/kagent-matrix-connector/internal/config"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
)

func roomIDs(a answer) []string {
	var ids []string
	rooms, _ := a.Data["rooms"].([]any)
	for _, r := range rooms {
		ids = append(ids, str(r.(map[string]any), "room_id"))
	}
	return ids
}

func TestRooms_SessionWithoutRoom(t *testing.T) {
	w := newWorld(t)
	w.session("a")
	other := w.session("other")
	w.room("!z:example.com", "dm", "Zed", store.RoomSettingsPatch{AgentsMayInitiate: on(true)})
	w.room("!b:example.com", "group", "Bee", store.RoomSettingsPatch{AgentsMayInitiate: on(true), AgentsMaySendFiles: on(true)})
	w.room("!c:example.com", "dm", "Cee", store.RoomSettingsPatch{})                                              // agents may not start a chat
	w.room("!d:example.com", "dm", "Dee", store.RoomSettingsPatch{AgentsMayInitiate: on(true)})                   // denied
	w.room("!e:example.com", "dm", "Eee", store.RoomSettingsPatch{AgentsMayInitiate: on(true)})                   // held by another session
	w.room("!f:example.com", "dm", "Eff", store.RoomSettingsPatch{AgentsMayInitiate: on(true), Paused: on(true)}) // paused
	w.policy.deny["!d:example.com"] = true
	w.bind("!e:example.com", other)
	a := w.call("a", "chat_rooms", nil)
	if got := roomIDs(a); !slices.Equal(got, []string{"!b:example.com", "!z:example.com"}) {
		t.Fatalf("rooms = %v", got)
	}
	first := a.Data["rooms"].([]any)[0].(map[string]any)
	if first["agents_may_send_files"] != true || first["agents_may_initiate"] != true || first["bound"] != false || first["kind"] != "group" || first["name"] != "Bee" {
		t.Errorf("room = %v", first)
	}
}

func TestRooms_BoundSessionSeesItsRoomOnly(t *testing.T) {
	w := newWorld(t)
	session := w.session("a")
	home(w, roomA)
	open(w, roomB)
	w.bind(roomA, session)
	a := w.call("a", "chat_rooms", nil)
	if got := roomIDs(a); !slices.Equal(got, []string{roomA}) {
		t.Fatalf("rooms = %v", got)
	}
	if a.Data["rooms"].([]any)[0].(map[string]any)["bound"] != true {
		t.Error("the own room is not marked bound")
	}
	w.policy.deny[roomA] = true // the room turns denied: it is no longer listed, and the send says so
	if got := roomIDs(w.call("a", "chat_rooms", nil)); len(got) != 0 {
		t.Errorf("rooms = %v", got)
	}
	refused(t, w.call("a", "chat_send", map[string]any{"text": "x"}), "room_not_allowed")
}

func TestRooms_MatchTheSendChecks(t *testing.T) {
	w := newWorld(t)
	w.session("a")
	for _, id := range []string{"!1:example.com", "!2:example.com", "!3:example.com", "!4:example.com"} {
		open(w, id)
	}
	w.policy.deny["!2:example.com"] = true
	w.room("!3:example.com", "dm", "Three", store.RoomSettingsPatch{Paused: on(true)})
	listed := roomIDs(w.call("a", "chat_rooms", nil))
	for _, id := range []string{"!1:example.com", "!2:example.com", "!3:example.com", "!4:example.com", "!nope:example.com"} {
		// Every listed room takes a send, every other one is refused; a send binds, so use a session each.
		token := "probe-" + id
		w.session(token)
		got := w.call(token, "chat_send", map[string]any{"text": "probe", "room_id": id})
		if slices.Contains(listed, id) == got.IsError {
			t.Errorf("room %s: listed=%v, send=%+v", id, slices.Contains(listed, id), got)
		}
	}
}

func TestRooms_HiddenNamesShowPseudonyms(t *testing.T) {
	w := newWorld(t)
	w.session("a")
	w.room(roomA, "dm", "Jane Example", store.RoomSettingsPatch{AgentsMayInitiate: on(true), AnonymizeNames: on(true)})
	w.room(roomB, "group", "Jane Example and friends", store.RoomSettingsPatch{AgentsMayInitiate: on(true)})
	for _, id := range []string{roomA, roomB} {
		if err := store.UpsertMembers(t.Context(), w.pool, id, map[string]store.MemberState{
			"@jane:example.com": {Membership: "join", DisplayName: "Jane Example"},
			"@bot:example.com":  {Membership: "join"},
		}, func(string) string { return "" }, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	a := w.call("a", "chat_rooms", nil)
	names := map[string]string{}
	for _, r := range a.Data["rooms"].([]any) {
		m := r.(map[string]any)
		names[str(m, "room_id")] = str(m, "name")
	}
	if !strings.HasPrefix(names[roomA], "user-") || strings.Contains(names[roomA], "Jane") {
		t.Errorf("hidden room is named %q", names[roomA])
	}
	if names[roomB] != "Jane Example and friends" {
		t.Errorf("shown room is named %q", names[roomB])
	}
}

// The prompt leaves the bridge bots out of the name of a hidden room, and the tool does the same.
func TestRooms_HiddenNameLeavesBridgeBotsOut(t *testing.T) {
	w := newWorld(t, func(c *config.Tools) { c.BridgeBots = []string{"@bridgebot:example.com"} })
	w.session("a")
	w.room(roomA, "dm", "Jane Example", store.RoomSettingsPatch{AgentsMayInitiate: on(true), AnonymizeNames: on(true)})
	if err := store.UpsertMembers(t.Context(), w.pool, roomA, map[string]store.MemberState{
		"@jane:example.com":      {Membership: "join", DisplayName: "Jane Example"},
		"@bridgebot:example.com": {Membership: "join", DisplayName: "Bridge Bot"},
		"@bot:example.com":       {Membership: "join"},
	}, func(string) string { return "" }, time.Now()); err != nil {
		t.Fatal(err)
	}
	rooms := w.call("a", "chat_rooms", nil).Data["rooms"].([]any)
	name := str(rooms[0].(map[string]any), "name")
	if n := strings.Count(name, "user-"); n != 1 {
		t.Errorf("hidden room is named %q, want the one person only", name)
	}
}

func TestRooms_Order(t *testing.T) {
	w := newWorld(t)
	session := w.session("a")
	w.room("!2:example.com", "dm", "Beta", store.RoomSettingsPatch{})
	w.bind("!2:example.com", session)
	if got := roomIDs(w.call("a", "chat_rooms", nil)); !slices.Equal(got, []string{"!2:example.com"}) {
		t.Errorf("rooms = %v", got)
	}
	w2 := newWorld(t)
	w2.session("a")
	w2.room("!x:example.com", "dm", "Beta", store.RoomSettingsPatch{AgentsMayInitiate: on(true)})
	w2.room("!y:example.com", "dm", "Alpha", store.RoomSettingsPatch{AgentsMayInitiate: on(true)})
	w2.room("!a:example.com", "dm", "Alpha", store.RoomSettingsPatch{AgentsMayInitiate: on(true)})
	if got := roomIDs(w2.call("a", "chat_rooms", nil)); !slices.Equal(got, []string{"!a:example.com", "!y:example.com", "!x:example.com"}) {
		t.Errorf("rooms = %v", got)
	}
}

func TestRooms_NeverShowTheInvitersName(t *testing.T) {
	w := newWorld(t)
	w.session("a")
	open(w, roomA)
	if _, err := w.pool.Exec(t.Context(), "UPDATE rooms SET membership = 'invite', name = NULL WHERE room_id = $1", roomA); err != nil {
		t.Fatal(err)
	}
	if _, err := w.pool.Exec(t.Context(), "INSERT INTO room_invites (room_id, name) VALUES ($1, 'Claimed name')", roomA); err != nil {
		t.Fatal(err)
	}
	a := w.call("a", "chat_rooms", nil)
	if strings.Contains(a.Text, "Claimed name") || strings.Contains(fmt.Sprint(a.Data), "Claimed name") {
		t.Errorf("answer shows the claim: %+v", a)
	}
}
