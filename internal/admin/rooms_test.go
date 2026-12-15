package admin

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/google/uuid"

	"github.com/szymonrychu/kagent-matrix-connector/internal/config"
	"github.com/szymonrychu/kagent-matrix-connector/internal/contract"
	"github.com/szymonrychu/kagent-matrix-connector/internal/policy"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
)

func roomPath(id string, rest ...string) string {
	p := "/matrix/rooms/" + url.PathEscape(id)
	for _, r := range rest {
		p += "/" + r
	}
	return p
}

func (w *world) settingsRow(room string) (agent, trigger *string, initiate, files, anon, paused bool, aliases []string, ok bool) {
	w.t.Helper()
	rows, err := w.pool.Query(w.t.Context(), "SELECT agent, trigger, agents_may_initiate, agents_may_send_files, anonymize_names, paused, agent_aliases FROM room_settings WHERE room_id = $1", room)
	if err != nil {
		w.t.Fatal(err)
	}
	defer rows.Close()
	if !rows.Next() {
		return
	}
	if err := rows.Scan(&agent, &trigger, &initiate, &files, &anon, &paused, &aliases); err != nil {
		w.t.Fatal(err)
	}
	return agent, trigger, initiate, files, anon, paused, aliases, true
}

func TestRoomList(t *testing.T) {
	w := newWorld(t)
	w.addRoom(dm, "dm", "Alice chat", alice, "Alice", bot, "Bot")
	w.addRoom(group, "group", "Team", alice, "Alice", bob, "Bob", "@c:example.com", "Carol")
	w.exec("INSERT INTO access_rules (list, kind, value) VALUES ('allow', 'room', $1)", dm)
	w.exec("INSERT INTO rooms (room_id, name, membership, inviter, message_request) VALUES ('!req:example.com', 'Stranger', 'join', '@facebookbot:example.com', true)")
	w.addInbound(group, bob, "Bob", "let me in", "ignored", "not_allowed")
	w.addInbound(group, bob, "Bob", "please", "ignored", "not_allowed")
	w.addInbound(dm, alice, "Alice", "hello", "new", "")

	body := w.get("/matrix/").Body.String()
	contains(t, body, "Alice chat", "Team", "Stranger", "Waiting for you", "Bob", "2 messages")
	lacks(t, body, "let me in", "please", "hello") // withheld text never shows in a list
}

func TestRoomPage(t *testing.T) {
	w := newWorld(t)
	w.addRoom(group, "group", "Team", alice, "Alice", bob, "Bob")
	w.exec("INSERT INTO access_rules (list, kind, value) VALUES ('deny', 'user', $1)", bob)
	w.addInbound(group, bob, "Bob", "denied text", "ignored", "denied: user")
	w.addInbound(group, alice, "Alice", "visible text", "handled", "")
	body := w.get(roomPath(group)).Body.String()
	contains(t, body, "Team", "Alice", "Bob", "visible text")
	lacks(t, body, "denied text")
	if rec := w.get(roomPath("!nobody:example.com")); rec.Code != http.StatusNotFound {
		t.Errorf("unknown room = %d, want 404", rec.Code)
	}
}

func TestRoomAgent_NotReady(t *testing.T) {
	w := newWorld(t)
	w.addRoom(dm, "dm", "Chat", alice, "Alice")
	w.exec("INSERT INTO room_settings (room_id, agent) VALUES ($1, 'ns/gone')", dm)

	body := w.get(roomPath(dm)).Body.String()
	contains(t, body, "ns/gone", "does not exist")

	w.exec("UPDATE room_settings SET agent = 'ns/sleeper' WHERE room_id = $1", dm)
	contains(t, w.get(roomPath(dm)).Body.String(), "ns/sleeper", "not ready")

	// A missing agent is refused and nothing changes.
	v := w.get(roomPath(dm)).Body.String()
	rec := w.post(roomPath(dm, "settings"), "v", versionOf(t, v), "agent", "ns/nothere")
	if got := noticeKey(t, rec); got != "agent_missing" {
		t.Errorf("notice = %q, want agent_missing", got)
	}
	if a, _, _, _, _, _, _, _ := w.settingsRow(dm); a == nil || *a != "ns/sleeper" {
		t.Errorf("agent after a refused save = %v", a)
	}
	// Not the form of an agent.
	if got := noticeKey(t, w.post(roomPath(dm, "settings"), "v", versionOf(t, v), "agent", "../x")); got != "agent_bad" {
		t.Errorf("notice = %q, want agent_bad", got)
	}
	// An agent that exists but is not ready is saved with a warning.
	rec = w.post(roomPath(dm, "settings"), "v", versionOf(t, v), "agent", "ns/helper")
	if got := noticeKey(t, rec); got != "saved" {
		t.Errorf("ready agent: notice = %q", got)
	}
	v = w.get(roomPath(dm)).Body.String()
	if got := noticeKey(t, w.post(roomPath(dm, "settings"), "v", versionOf(t, v), "agent", "ns/sleeper")); got != "agent_not_ready" {
		t.Errorf("sleeping agent: notice = %q, want agent_not_ready", got)
	}
}

func TestKagentDown_PageWorks(t *testing.T) {
	w := newWorld(t)
	w.addRoom(dm, "dm", "Chat", alice, "Alice")
	w.exec("INSERT INTO room_settings (room_id, agent) VALUES ($1, 'ns/helper')", dm)
	w.fk.Close()

	for _, p := range []string{"/matrix/", roomPath(dm), "/matrix/settings", "/matrix/rules", "/matrix/messages", "/matrix/people", "/matrix/requests"} {
		if rec := w.get(p); rec.Code != http.StatusOK {
			t.Errorf("GET %s with kagent down = %d", p, rec.Code)
		}
	}
	contains(t, w.get(roomPath(dm)).Body.String(), "list of agents is not available", "ns/helper")
	contains(t, w.get("/matrix/settings").Body.String(), "list of agents is not available")

	v := versionOf(t, w.get(roomPath(dm)).Body.String())
	// Another agent cannot be checked, so it is not set; the same one, and other fields, can be.
	if got := noticeKey(t, w.post(roomPath(dm, "settings"), "v", v, "agent", "ns/other")); got != "agent_unavailable" {
		t.Errorf("notice = %q, want agent_unavailable", got)
	}
	if got := noticeKey(t, w.post(roomPath(dm, "settings"), "v", v, "agent", "ns/helper", "trigger", "mention")); got != "saved" {
		t.Errorf("same agent: notice = %q, want saved", got)
	}
	if a, tr, _, _, _, _, _, _ := w.settingsRow(dm); *a != "ns/helper" || *tr != "mention" {
		t.Errorf("row = %v %v", a, tr)
	}
}

func TestRoomSettings(t *testing.T) {
	w := newWorld(t)
	w.addRoom(group, "group", "Team", alice, "Alice", bob, "Bob")
	page := func() string { return versionOf(t, w.get(roomPath(group)).Body.String()) }

	rec := w.post(roomPath(group, "settings"), "v", page(), "agent", agent1, "trigger", "all",
		"agents_may_initiate", "on", "agents_may_send_files", "off", "anonymize_names", "on", "paused", "off",
		"aliases", " @Bot \nbot\nAgent\n")
	if got := noticeKey(t, rec); got != "saved" {
		t.Fatalf("notice = %q", got)
	}
	a, tr, init, files, anon, paused, aliases, ok := w.settingsRow(group)
	if !ok || *a != agent1 || *tr != "all" || !init || files || !anon || paused || len(aliases) != 2 || aliases[0] != "Bot" || aliases[1] != "Agent" {
		t.Fatalf("row = %v %v %v %v %v %v %v", a, tr, init, files, anon, paused, aliases)
	}

	// A field the form does not name keeps its value.
	if got := noticeKey(t, w.post(roomPath(group, "settings"), "v", page(), "trigger", "mention")); got != "saved" {
		t.Fatal(got)
	}
	a, tr, init, _, anon, _, aliases, _ = w.settingsRow(group)
	if *a != agent1 || *tr != "mention" || !init || !anon || len(aliases) != 2 {
		t.Errorf("omitted fields changed: %v %v %v %v %v", a, tr, init, anon, aliases)
	}

	// Clearing: an empty agent and trigger mean the defaults.
	w.post(roomPath(group, "settings"), "v", page(), "agent", "", "trigger", "", "aliases", "")
	a, tr, _, _, _, _, aliases, _ = w.settingsRow(group)
	if a != nil || tr != nil || len(aliases) != 0 {
		t.Errorf("not cleared: %v %v %v", a, tr, aliases)
	}

	// Invalid input changes nothing.
	w.post(roomPath(group, "settings"), "v", page(), "aliases", "keep")
	for name, kv := range map[string][]string{
		"trigger":  {"trigger", "sometimes", "paused", "on"},
		"flag":     {"paused", "maybe"},
		"alias":    {"aliases", "!!!", "paused", "on"},
		"too long": {"aliases", "xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"},
	} {
		got := noticeKey(t, w.post(roomPath(group, "settings"), append([]string{"v", page()}, kv...)...))
		if got == "saved" {
			t.Errorf("%s: saved", name)
		}
	}
	if _, tr, _, _, _, paused, aliases, _ := w.settingsRow(group); tr != nil || paused || len(aliases) != 1 || aliases[0] != "keep" {
		t.Errorf("a refused save changed the row: %v %v %v", tr, paused, aliases)
	}

	if rec := w.post(roomPath("!nope:example.com", "settings"), "v", "0", "paused", "on"); noticeKey(t, rec) != "room_gone" && rec.Code != http.StatusNotFound {
		t.Errorf("unknown room: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if n := w.count("SELECT count(*) FROM room_settings WHERE room_id = '!nope:example.com'"); n != 0 {
		t.Error("settings were stored for an unknown room")
	}
}

func TestRoomSettings_StaleFormRefused(t *testing.T) {
	w := newWorld(t)
	w.addRoom(group, "group", "Team", alice, "Alice")
	old := versionOf(t, w.get(roomPath(group)).Body.String())
	// Somebody else pauses the room after this form was drawn.
	if _, err := store.SetRoomSettings(t.Context(), w.pool, group, store.RoomSettingsPatch{Paused: store.Put(true)}); err != nil {
		t.Fatal(err)
	}
	rec := w.post(roomPath(group, "settings"), "v", old, "paused", "off", "agents_may_initiate", "on")
	if got := noticeKey(t, rec); got != "stale" {
		t.Errorf("notice = %q, want stale", got)
	}
	_, _, init, _, _, paused, _, _ := w.settingsRow(group)
	if !paused || init {
		t.Errorf("a stale form changed the row: paused=%v initiate=%v", paused, init)
	}
}

func TestNewConversation_ReleasesBinding(t *testing.T) {
	w := newWorld(t)
	w.addRoom(dm, "dm", "Chat", alice, "Alice")
	session := uuid.New()
	w.bind(dm, session, "done")
	contains(t, w.get(roomPath(dm)).Body.String(), "New conversation")

	rec := w.post(roomPath(dm, "new-conversation"))
	if got := noticeKey(t, rec); got != "new_conversation_done" {
		t.Errorf("notice = %q", got)
	}
	if loc := rec.Header().Get("Location"); loc[:len(roomPath(dm))] != roomPath(dm) {
		t.Errorf("location = %q, want the room page", loc)
	}
	b, err := store.ActiveBindingForRoom(t.Context(), w.pool, dm)
	if err != nil || b != nil {
		t.Fatalf("active binding = %+v, %v; want none", b, err)
	}
	var reason string
	if err := w.pool.QueryRow(t.Context(), "SELECT release_reason FROM bindings WHERE session_id = $1", session).Scan(&reason); err != nil || reason != "new_conversation" {
		t.Errorf("release reason = %q, %v", reason, err)
	}
	// The next message can reserve the room for a new session.
	var runID int64
	if err := w.pool.QueryRow(t.Context(), "INSERT INTO runs (room_id, agent, kind, status) VALUES ($1, $2, 'first', 'starting') RETURNING id", dm, agent1).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	if err := store.InTx(t.Context(), w.pool, func(tx pgxTx) error {
		ok, err := store.ReserveBinding(t.Context(), tx, dm, runID)
		if err == nil && !ok {
			t.Error("the room could not be reserved after the release")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// Twice: nothing to release now, says so and changes nothing.
	w.exec("UPDATE runs SET status = 'done' WHERE id = $1", runID)
	w.exec("UPDATE bindings SET released_at = now(), release_reason = 'x' WHERE room_id = $1 AND released_at IS NULL", dm)
	if got := noticeKey(t, w.post(roomPath(dm, "new-conversation"))); got != "new_conversation_none" {
		t.Errorf("notice = %q, want new_conversation_none", got)
	}
}

func TestNewConversation_RefusedWhileRunOpen(t *testing.T) {
	w := newWorld(t)
	w.addRoom(dm, "dm", "Chat", alice, "Alice")
	session := uuid.New()
	run := w.bind(dm, session, "done")
	for _, status := range []string{"starting", "running", "waiting"} {
		w.exec("UPDATE runs SET status = $1 WHERE id = $2", status, run)
		rec := w.post(roomPath(dm, "new-conversation"))
		if got := noticeKey(t, rec); got != "new_conversation_run_open" {
			t.Errorf("%s: notice = %q", status, got)
		}
		contains(t, w.follow(rec), "being answered")
		b, _ := store.ActiveBindingForRoom(t.Context(), w.pool, dm)
		if b == nil || b.ReleasedAt != nil {
			t.Errorf("%s: the binding was released", status)
		}
	}
}

func TestAllow_WaitingSender(t *testing.T) {
	w := newWorld(t)
	w.addRoom(dm, "dm", "Alice chat", alice, "Alice", bot, "Bot")
	cfg := config.Policy{Identity: w.cfg.Identity, RoomPolicy: w.cfg.RoomPolicy, MaxQueuedPerRoom: 20}
	intake := policy.NewIntake(cfg)
	decide := func(n int) contract.Verdict {
		var v contract.Verdict
		room, err := store.RoomByID(t.Context(), w.pool, dm)
		if err != nil {
			t.Fatal(err)
		}
		err = store.InTx(t.Context(), w.pool, func(tx pgxTx) error {
			var err error
			v, err = intake.Decide(t.Context(), tx, room, contract.Message{EventID: "$m" + url.QueryEscape(string(rune('a'+n))), RoomID: dm, Sender: alice, Body: "hello"})
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	if v := decide(0); v.Status != "ignored" || v.Reason != policy.NotAllowed {
		t.Fatalf("before: %+v", v)
	}
	w.addInbound(dm, alice, "Alice", "hello", "ignored", "not_allowed")
	contains(t, w.get("/matrix/").Body.String(), "Waiting for you", "Alice chat")

	rec := w.post(roomPath(dm, "allow"), "agent", agent1)
	if got := noticeKey(t, rec); got != "allowed" {
		t.Fatalf("notice = %q", got)
	}
	if n := w.count("SELECT count(*) FROM access_rules WHERE list = 'allow' AND kind = 'room' AND value = $1", dm); n != 1 {
		t.Errorf("room rules = %d, want 1", n)
	}
	if a, _, _, _, _, _, _, _ := w.settingsRow(dm); a == nil || *a != agent1 {
		t.Errorf("agent = %v", a)
	}
	if v := decide(1); v.Status != "new" {
		t.Errorf("after: %+v, want new", v)
	}
	// Again: nothing is added twice.
	w.post(roomPath(dm, "allow"), "agent", agent1)
	if n := w.count("SELECT count(*) FROM access_rules"); n != 1 {
		t.Errorf("rules = %d after a second click", n)
	}
	if n := w.count("SELECT count(*) FROM room_requests"); n != 0 {
		t.Errorf("a plain room queued %d requests", n)
	}
}

func TestAllow_NeedsAnAgent(t *testing.T) {
	w := newWorld(t)
	w.addRoom(dm, "dm", "Chat", alice, "Alice")
	for _, kv := range [][]string{{}, {"agent", "ns/nothere"}, {"agent", "nonsense"}} {
		rec := w.post(roomPath(dm, "allow"), kv...)
		if got := noticeKey(t, rec); got == "allowed" {
			t.Errorf("%v: allowed", kv)
		}
	}
	if n := w.count("SELECT count(*) FROM access_rules"); n != 0 {
		t.Errorf("rules = %d, want none", n)
	}
	// With a default agent the room needs none of its own.
	w.exec("UPDATE settings SET default_agent = $1", agent1)
	if got := noticeKey(t, w.post(roomPath(dm, "allow"))); got != "allowed" {
		t.Errorf("with a default agent: %q", got)
	}
	if n := w.count("SELECT count(*) FROM access_rules"); n != 1 {
		t.Errorf("rules = %d, want 1", n)
	}
}

func TestAllow_MessageRequestQueuesAccept(t *testing.T) {
	w := newWorld(t)
	w.addRoom(group, "group", "Team", alice, "Alice")
	w.exec("UPDATE rooms SET message_request = true WHERE room_id = $1", group)
	rec := w.post(roomPath(group, "allow"), "agent", agent1)
	if got := noticeKey(t, rec); got != "allowed_accept" {
		t.Errorf("notice = %q", got)
	}
	rows := w.count("SELECT count(*) FROM room_requests WHERE action = 'accept' AND status = 'confirmed' AND room_id = $1", group)
	if rows != 1 {
		t.Fatalf("accept requests = %d, want 1", rows)
	}
	w.post(roomPath(group, "allow"), "agent", agent1)
	if n := w.count("SELECT count(*) FROM room_requests"); n != 1 {
		t.Errorf("requests = %d after a second click", n)
	}

	w.exec("INSERT INTO rooms (room_id, membership, inviter) VALUES ('!inv:example.com', 'invite', '@b:example.com')")
	w.post(roomPath("!inv:example.com", "allow"), "agent", agent1)
	if n := w.count("SELECT count(*) FROM room_requests WHERE room_id = '!inv:example.com' AND action = 'accept'"); n != 1 {
		t.Errorf("invited room accept requests = %d, want 1", n)
	}
}

func TestAllow_UnknownRoom(t *testing.T) {
	w := newWorld(t)
	rec := w.post(roomPath("!nope:example.com", "allow"), "agent", agent1)
	if noticeKey(t, rec) != "room_gone" && rec.Code != http.StatusNotFound {
		t.Errorf("unknown room: %d", rec.Code)
	}
	if n := w.count("SELECT count(*) FROM access_rules"); n != 0 {
		t.Error("a rule was added for an unknown room")
	}
}

func TestAllow_RoomVersion12ID(t *testing.T) {
	w := newWorld(t)
	id := "!OBcFGV30jyOrJmTuKqlh-rHGj8vXBVczfgjZQWif_Mw"
	w.exec("INSERT INTO rooms (room_id, membership) VALUES ($1, 'join')", id)
	if got := noticeKey(t, w.post(roomPath(id, "allow"), "agent", agent1)); got != "allowed" {
		t.Errorf("notice = %q", got)
	}
	if n := w.count("SELECT count(*) FROM access_rules WHERE value = $1", id); n != 1 {
		t.Errorf("rules = %d", n)
	}
}

func TestPeople(t *testing.T) {
	w := newWorld(t)
	w.addRoom(group, "group", "Team", alice, "Alice A", bob, "Bob B")
	w.exec("INSERT INTO access_rules (list, kind, value) VALUES ('allow', 'user', $1), ('deny', 'user', $2)", alice, bob)
	body := w.get("/matrix/people").Body.String()
	contains(t, body, "Alice A", "Bob B", "Team", "allowed", "blocked")
	body = w.get("/matrix/people?q=bob").Body.String()
	contains(t, body, "Bob B")
	lacks(t, body, "Alice A")
}

func TestRoomList_InvitedRoomShowsTheInvitersClaimBesideIdAndInviter(t *testing.T) {
	w := newWorld(t)
	const evil = `<script>alert(1)</script>`
	w.exec("INSERT INTO rooms (room_id, membership, inviter) VALUES ('!inv:example.com', 'invite', '@b:example.com')")
	w.exec("INSERT INTO room_invites (room_id, name) VALUES ('!inv:example.com', 'Team chat')")
	w.exec("INSERT INTO rooms (room_id, membership, inviter) VALUES ('!evil:example.com', 'invite', '@c:example.com')")
	w.exec("INSERT INTO room_invites (room_id, name) VALUES ('!evil:example.com', $1)", evil)
	w.exec("INSERT INTO rooms (room_id, membership, inviter) VALUES ('!plain:example.com', 'invite', '@d:example.com')")
	// a claim left on a room that is not an invite any more is not shown
	w.exec("INSERT INTO rooms (room_id, name, membership) VALUES ('!joined:example.com', 'Own name', 'join')")
	w.exec("INSERT INTO room_invites (room_id, name) VALUES ('!joined:example.com', 'Stale claim')")
	body := w.get("/matrix/").Body.String()
	contains(t, body, "Waiting for you", "Team chat", "!inv:example.com", "@b:example.com", "!evil:example.com", "@c:example.com", "!plain:example.com", "claims")
	lacks(t, body, evil, "<script", "Stale claim")
	contains(t, w.get(roomPath("!inv:example.com")).Body.String(), "Team chat", "claims")
}
