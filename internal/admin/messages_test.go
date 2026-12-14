package admin

import (
	"net/url"
	"regexp"
	"strings"
	"testing"
)

func TestMessages_Filters(t *testing.T) {
	w := newWorld(t)
	w.addRoom(dm, "dm", "Chat", alice, "Alice")
	w.addRoom(group, "group", "Team", bob, "Bob")
	w.addInbound(dm, alice, "Alice", "hello one", "handled", "")
	w.addInbound(group, bob, "Bob", "hello two", "ignored", "not_allowed")
	w.addInbound(dm, alice, "Alice", "hello three", "ignored", "not_mentioned")
	w.addInbound(group, bob, "Bob", "hello four", "handled", "")

	all := w.get("/matrix/messages").Body.String()
	contains(t, all, "hello one", "hello two", "hello three", "hello four")
	if strings.Index(all, "hello four") > strings.Index(all, "hello one") {
		t.Error("the newest message is not first")
	}
	ignored := w.get("/matrix/messages?status=ignored").Body.String()
	contains(t, ignored, "hello two", "hello three")
	lacks(t, ignored, "hello one", "hello four")
	room := w.get("/matrix/messages?room=" + url.QueryEscape(dm)).Body.String()
	contains(t, room, "hello one", "hello three")
	lacks(t, room, "hello two", "hello four")
	both := w.get("/matrix/messages?room=" + url.QueryEscape(dm) + "&status=ignored").Body.String()
	contains(t, both, "hello three")
	lacks(t, both, "hello one")
	for _, bad := range []string{"status=bogus", "before=zzz", "limit=0", "limit=x"} {
		if rec := w.get("/matrix/messages?" + bad); rec.Code != 200 || strings.Contains(rec.Body.String(), "hello one") {
			t.Errorf("%s: %d, the list should be empty or refused", bad, rec.Code)
		}
	}
}

func TestMessages_Paging(t *testing.T) {
	w := newWorld(t)
	w.addRoom(dm, "dm", "Chat", alice, "Alice")
	for _, b := range []string{"m1", "m2", "m3", "m4", "m5"} {
		w.addInbound(dm, alice, "Alice", "text "+b, "handled", "")
	}
	next := regexp.MustCompile(`href="(/matrix/messages\?[^"]*before=[^"]+)"`)
	page1 := w.get("/matrix/messages?limit=2").Body.String()
	contains(t, page1, "text m5", "text m4")
	lacks(t, page1, "text m3")
	m := next.FindStringSubmatch(page1)
	if m == nil {
		t.Fatal("no link to older messages")
	}
	page2 := w.get(strings.ReplaceAll(m[1], "&amp;", "&")).Body.String()
	contains(t, page2, "text m3", "text m2")
	lacks(t, page2, "text m4", "text m5")
	m = next.FindStringSubmatch(page2)
	page3 := w.get(strings.ReplaceAll(m[1], "&amp;", "&")).Body.String()
	contains(t, page3, "text m1")
	if next.MatchString(page3) {
		t.Error("a link to older messages on the last page")
	}
}

func TestMessages_WithheldRowsShowOnlyTheReason(t *testing.T) {
	w := newWorld(t)
	w.addRoom(group, "group", "Team", bob, "Bob")
	w.addInbound(group, bob, "Bob", "", "ignored", "denied: user")
	w.addInbound(group, bob, "Bob", "", "ignored", "room_encrypted")
	w.exec(`UPDATE inbound SET raw = '{"secret":"raw-event-text"}'::jsonb, body = 'kept text' WHERE reason = 'room_encrypted'`)
	body := w.get("/matrix/messages").Body.String()
	contains(t, body, "text not kept", "blocked")
	lacks(t, body, "raw-event-text", "secret")
	// A row that kept its text for the owner (waiting) shows it, raw never.
	w.addInbound(group, bob, "Bob", "please let me in", "ignored", "not_allowed")
	w.exec(`UPDATE inbound SET raw = '{"secret":"raw-event-text"}'::jsonb WHERE reason = 'not_allowed'`)
	body = w.get("/matrix/messages").Body.String()
	contains(t, body, "please let me in")
	lacks(t, body, "raw-event-text")
}

func TestMessages_RoomFeedHasAnswersToo(t *testing.T) {
	w := newWorld(t)
	w.addRoom(dm, "dm", "Chat", alice, "Alice")
	w.addInbound(dm, alice, "Alice", "question text", "handled", "")
	w.exec("INSERT INTO outbound (room_id, kind, event_type, body, txn_id, status) VALUES ($1, 'agent', 'm.room.message', 'answer text', 'kmc-s1-0', 'sent')", dm)
	w.exec("INSERT INTO outbound (room_id, kind, event_type, body, txn_id, status) VALUES ($1, 'notice', 'com.beeper.accept_message_request', '', 'kmc-d1-1', 'sent')", dm)
	feed := w.get("/matrix/messages?room=" + url.QueryEscape(dm)).Body.String()
	contains(t, feed, "question text", "answer text")
	if strings.Index(feed, "answer text") > strings.Index(feed, "question text") {
		t.Error("the answer, which is newer, is not first")
	}
	// The global list is what people wrote.
	lacks(t, w.get("/matrix/messages").Body.String(), "answer text")
}
