package admin

import (
	"bytes"
	"context"
	"html"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
)

var linkRe = regexp.MustCompile(`(?:href|action)="(/matrix[^"]*)"`)

// TestLinksWork follows every link and form address of the pages, with a chat whose id holds
// characters that need escaping, and checks that each answers and that the chat link shows the chat.
func TestLinksWork(t *testing.T) {
	w := newWorld(t)
	odd := "!we ird&x=1?y#z/w:example.com"
	w.addRoom(odd, "group", "Odd room", alice, "Alice", bob, "Bob")
	w.addRoom(dm, "dm", "Plain", alice, "Alice")
	w.addInbound(odd, alice, "Alice", "message in the odd room", "handled", "")
	w.addInbound(odd, bob, "Bob", "waiting words", "ignored", "not_allowed")
	w.exec("INSERT INTO access_rules (list, kind, value) VALUES ('allow', 'user', $1), ('deny', 'room', $2)", alice, odd)
	w.exec("INSERT INTO room_requests (action, status, target_kind, target, display_name, room_id) VALUES ('open', 'done', 'matrix', $1, 'Bob', $2)", bob, odd)
	w.exec("INSERT INTO room_settings (room_id, agent) VALUES ($1, 'ns/helper')", odd)

	seen := map[string]bool{}
	queue := []string{"/matrix/"}
	var sawMessages bool
	for len(queue) > 0 && len(seen) < 80 {
		p := queue[0]
		queue = queue[1:]
		if seen[p] {
			continue
		}
		seen[p] = true
		rec := w.get(p)
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s = %d", p, rec.Code)
			continue
		}
		body := rec.Body.String()
		if strings.HasPrefix(p, "/matrix/messages?room=") && strings.Contains(body, "message in the odd room") {
			sawMessages = true
		}
		for _, m := range linkRe.FindAllStringSubmatch(body, -1) {
			link := html.UnescapeString(m[1])
			// Forms that change something are posts; only follow addresses of pages.
			if strings.HasPrefix(link, "/matrix/") && !strings.Contains(link, "/allow") && !strings.Contains(link, "block") &&
				!strings.Contains(link, "/settings") || link == "/matrix/settings" {
				if !strings.HasSuffix(link, "/new-conversation") && !strings.Contains(link, "/permission") && !strings.HasSuffix(link, "/preview") && !strings.Contains(link, "/approve") && !strings.Contains(link, "/reject") && !strings.Contains(link, "/preamble") && link != "/matrix/rules" || link == "/matrix/rules" {
					queue = append(queue, link)
				}
			}
		}
	}
	if !sawMessages {
		t.Error("the link to all messages of the odd chat does not show its messages")
	}
	if len(seen) < 8 {
		t.Errorf("only %d pages were reached", len(seen))
	}
}

func TestMessagesLink_QueryEscapedOnce(t *testing.T) {
	w := newWorld(t)
	w.addRoom(group, "group", "Team", alice, "Alice")
	body := w.get(roomPath(group)).Body.String()
	want := `href="/matrix/messages?room=%21group%3aexample.com"`
	if !strings.Contains(strings.ToLower(body), want) {
		t.Errorf("link is not escaped once; page has %q", regexp.MustCompile(`/matrix/messages\?room=[^"]*`).FindString(body))
	}
}

func TestPost_OnlyThePublicOrigin(t *testing.T) {
	w := newWorld(t)
	kv := url.Values{"list": {"deny"}, "kind": {"user"}, "value": {bob}}
	for name, c := range map[string]req{
		"the Host of the request itself": {method: http.MethodPost, path: "/matrix/rules", form: kv, host: "other.example.com", header: http.Header{"Origin": {"https://other.example.com"}}},
		"another scheme":                 {method: http.MethodPost, path: "/matrix/rules", form: kv, header: http.Header{"Origin": {"http://kagent.example.com"}}},
		"another port":                   {method: http.MethodPost, path: "/matrix/rules", form: kv, header: http.Header{"Origin": {"https://kagent.example.com:8443"}}},
		"a sub domain":                   {method: http.MethodPost, path: "/matrix/rules", form: kv, header: http.Header{"Origin": {"https://x.kagent.example.com"}}},
	} {
		if rec := w.do(c); rec.Code != http.StatusForbidden {
			t.Errorf("%s: %d, want 403", name, rec.Code)
		}
	}
	if n := w.count("SELECT count(*) FROM access_rules"); n != 0 {
		t.Error("a refused post changed the rules")
	}
	ok := req{method: http.MethodPost, path: "/matrix/rules", form: kv, header: http.Header{"Origin": {"https://kagent.example.com"}}}
	if rec := w.do(ok); rec.Code != http.StatusSeeOther {
		t.Errorf("the public origin: %d", rec.Code)
	}
}

func TestAllow_BlockedChatAcceptsNothing(t *testing.T) {
	w := newWorld(t)
	w.addRoom(group, "group", "Team", alice, "Alice")
	w.exec("UPDATE rooms SET message_request = true WHERE room_id = $1", group)
	w.exec("INSERT INTO access_rules (list, kind, value) VALUES ('deny', 'room', $1)", group)
	if got := noticeKey(t, w.post(roomPath(group, "allow"), "agent", agent1)); got != "allow_blocked" {
		t.Errorf("notice = %q, want allow_blocked", got)
	}
	if n := w.count("SELECT count(*) FROM room_requests"); n != 0 {
		t.Errorf("a blocked chat got %d requests", n)
	}
	// A blocked person in the chat does the same.
	w.addRoom(dm, "dm", "Chat", bob, "Bob")
	w.exec("UPDATE rooms SET message_request = true WHERE room_id = $1", dm)
	w.exec("INSERT INTO access_rules (list, kind, value) VALUES ('deny', 'user', $1)", bob)
	w.post(roomPath(dm, "allow"), "agent", agent1)
	if n := w.count("SELECT count(*) FROM room_requests"); n != 0 {
		t.Errorf("a chat with a blocked person got %d requests", n)
	}
}

func TestAllow_NotOfferedWhereItDoesNothing(t *testing.T) {
	w := newWorld(t)
	w.addRoom(group, "group", "Secret chat", alice, "Alice")
	w.exec("UPDATE rooms SET encrypted = true WHERE room_id = $1", group)
	w.addRoom(dm, "dm", "Bridge chat", alice, "Alice")
	w.exec("UPDATE rooms SET kind = 'infrastructure' WHERE room_id = $1", dm)
	for _, id := range []string{group, dm} {
		body := w.get(roomPath(id)).Body.String()
		contains(t, body, "never answered")
		lacks(t, body, "Allow this chat", "Block this chat")
		if got := noticeKey(t, w.post(roomPath(id, "allow"), "agent", agent1)); got != "room_never" {
			t.Errorf("allow: %q", got)
		}
		if got := noticeKey(t, w.post(roomPath(id, "block"))); got != "room_never" {
			t.Errorf("block: %q", got)
		}
	}
	if n := w.count("SELECT count(*) FROM access_rules"); n != 0 {
		t.Errorf("rules = %d", n)
	}
}

func TestBlock_OneStep(t *testing.T) {
	w := newWorld(t)
	w.addRoom(group, "group", "Team", alice, "Alice")
	contains(t, w.get(roomPath(group)).Body.String(), "Block this chat")
	if got := noticeKey(t, w.post(roomPath(group, "block"))); got != "blocked" {
		t.Fatalf("notice = %q", got)
	}
	if n := w.count("SELECT count(*) FROM access_rules WHERE list = 'deny' AND kind = 'room' AND value = $1", group); n != 1 {
		t.Errorf("deny rules = %d", n)
	}
	w.post(roomPath(group, "block"))
	if n := w.count("SELECT count(*) FROM access_rules"); n != 1 {
		t.Errorf("rules = %d after a second click", n)
	}
	body := w.get(roomPath(group)).Body.String()
	contains(t, body, "blocked by rule")
	lacks(t, body, "Block this chat")
	if got := noticeKey(t, w.post(roomPath("!nope:example.com", "block"))); got != "room_gone" {
		t.Errorf("unknown room: %q", got)
	}
}

func TestEmptyForm_ChangesNothingAndSaysSo(t *testing.T) {
	w := newWorld(t)
	w.addRoom(group, "group", "Team", alice, "Alice")
	if got := noticeKey(t, w.post(roomPath(group, "settings"), "v", "0")); got != "nothing_to_save" {
		t.Errorf("room: %q", got)
	}
	if n := w.count("SELECT count(*) FROM room_settings"); n != 0 {
		t.Error("an empty form stored a row")
	}
	if got := noticeKey(t, w.post("/matrix/settings")); got != "nothing_to_save" {
		t.Errorf("settings: %q", got)
	}
}

func TestPanic_PlainErrorPageWithHeaders(t *testing.T) {
	w := newWorld(t)
	s := &Server{verifier: NewVerifier(w.cfg), log: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))}
	h := s.guard(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom with a name: Alice") }))
	r := httptest.NewRequest(http.MethodGet, "/matrix/", nil)
	r.Header.Set("Authorization", "Bearer "+w.token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", rec.Code)
	}
	if rec.Header().Get("Content-Security-Policy") != wantPolicy {
		t.Error("no policy header on the error page")
	}
	lacks(t, rec.Body.String(), "boom", "Alice")
}

func TestFailed_LogsOperationAndSQLState(t *testing.T) {
	var buf bytes.Buffer
	s := &Server{log: slog.New(slog.NewTextHandler(&buf, nil))}
	s.pages, _ = loadPages()
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/matrix/", nil)
	s.failed(rec, r, "rooms", &pgconn.PgError{Code: "23505", Message: "duplicate key value for Alice Secret", Detail: "Key (name)=(Alice Secret)"})
	log := buf.String()
	contains(t, log, "rooms", "23505")
	lacks(t, log, "Alice", "Secret", "duplicate")
}

func TestNames_StrangersCannotLookAlike(t *testing.T) {
	w := newWorld(t)
	w.addRoom(group, "group", "Team\u202e", "@facebook_300:example.com", "Sam\u200b", "@facebook_301:example.com", "Sam")
	w.exec("UPDATE rooms SET message_request = true WHERE room_id = $1", group)
	w.addInbound(group, "@facebook_300:example.com", "Sam\u200b", "hello", "ignored", "not_allowed")
	w.addInbound(group, "@facebook_301:example.com", "Sam", "hello", "ignored", "not_allowed")
	w.exec("INSERT INTO room_requests (action, status, candidates) VALUES ('open', 'candidates', $1::jsonb)",
		`[{"user_id":"@one:example.com","display_name":"Sam\u202e","facebook_id":"11"},{"user_id":"@two:example.com","display_name":"Sam","facebook_id":"22"}]`)
	for _, p := range []string{"/matrix/", roomPath(group), "/matrix/requests", "/matrix/people", "/matrix/messages"} {
		body := w.get(p).Body.String()
		lacks(t, body, "\u202e", "\u200b")
		if p != "/matrix/requests" && p != "/matrix/messages" {
			contains(t, body, "[U202E]")
		}
	}
	room := w.get("/matrix/").Body.String()
	contains(t, room, "@facebook_300:example.com", "@facebook_301:example.com", "[U200B]")
	req := w.get("/matrix/requests").Body.String()
	contains(t, req, "@one:example.com", "@two:example.com", "Facebook 11", "Facebook 22", "[U202E]")
	if got := safe("a\nb\x00c\u2066d"); got != "a bc[U2066]d" {
		t.Errorf("safe = %q", got)
	}
	if got := safeText("a\nb\tc"); got != "a\nb\tc" {
		t.Errorf("safeText = %q", got)
	}
}

type countTracer struct{ n atomic.Int64 }

func (c *countTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	c.n.Add(1)
	return ctx
}
func (c *countTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestRoomList_QueriesDoNotGrowWithRooms(t *testing.T) {
	w := newWorld(t)
	cfg := w.pool.Config()
	tracer := &countTracer{}
	cfg.ConnConfig.Tracer = tracer
	counted, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(counted.Close)
	h, err := New(counted, w.kc, w.cfg)
	if err != nil {
		t.Fatal(err)
	}
	w.h = h
	measure := func() int64 {
		before := tracer.n.Load()
		if rec := w.get("/matrix/"); rec.Code != http.StatusOK {
			t.Fatalf("status %d", rec.Code)
		}
		return tracer.n.Load() - before
	}
	w.addRoom(dm, "dm", "One", alice, "Alice")
	few := measure()
	for i := 0; i < 15; i++ {
		id := "!r" + string(rune('a'+i)) + ":example.com"
		w.addRoom(id, "group", "Room "+id, bob, "Bob")
		w.exec("INSERT INTO room_settings (room_id, agent) VALUES ($1, 'ns/helper')", id)
	}
	many := measure()
	if many != few {
		t.Errorf("the chat list ran %d queries for 1 room and %d for 16", few, many)
	}
	var _ store.DB = counted
}

func TestPost_WithoutOriginAndFetchSiteRefused(t *testing.T) {
	w := newWorld(t)
	rec := w.do(req{method: http.MethodPost, path: "/matrix/rules", form: url.Values{"list": {"deny"}, "kind": {"user"}, "value": {bob}}, bare: true})
	if rec.Code != http.StatusForbidden {
		t.Errorf("a post with neither header = %d, want 403", rec.Code)
	}
	if n := w.count("SELECT count(*) FROM access_rules"); n != 0 {
		t.Error("it changed the rules")
	}
	if rec.Header().Get("Content-Security-Policy") != wantPolicy {
		t.Error("no policy header on the refusal")
	}
	// Either header alone is enough.
	if rec := w.do(req{method: http.MethodPost, path: "/matrix/rules", form: url.Values{"list": {"deny"}, "kind": {"user"}, "value": {bob}}, bare: true, header: http.Header{"Origin": {"https://kagent.example.com"}}}); rec.Code != http.StatusSeeOther {
		t.Errorf("Origin alone = %d", rec.Code)
	}
}

func TestUnblock(t *testing.T) {
	w := newWorld(t)
	w.addRoom(group, "group", "Team", alice, "Alice")
	w.exec("INSERT INTO access_rules (list, kind, value) VALUES ('allow', 'room', $1)", group)
	before := w.get(roomPath(group)).Body.String()
	contains(t, before, "allowed by rule")
	lacks(t, before, "Unblock this chat")

	// Blocking: says what happens to waiting answers, then there is a way back.
	contains(t, before, "Nothing more is sent to the chat")
	w.post(roomPath(group, "block"))
	blocked := w.get(roomPath(group)).Body.String()
	contains(t, blocked, "This chat is blocked", "Unblock this chat")
	lacks(t, blocked, `action="/matrix/rooms/`+url.PathEscape(group)+`/block"`)
	rule := w.ruleID("deny", "room", group)
	seen := seenOf(t, blocked)

	// Refused when the rule changed after it was shown, or is not about this chat.
	other := w.ruleID("allow", "room", group)
	w.exec("UPDATE access_rules SET note = 'edited' WHERE id = $1", rule)
	if got := noticeKey(t, w.post(roomPath(group, "unblock"), "rule", strconv.FormatInt(rule, 10), "seen", seen)); got != "rule_changed" {
		t.Errorf("changed: %q", got)
	}
	blocked = w.get(roomPath(group)).Body.String()
	seen = seenOf(t, blocked)
	if got := noticeKey(t, w.post(roomPath(group, "unblock"), "rule", strconv.FormatInt(other, 10), "seen", seen)); got != "rule_changed" {
		t.Errorf("another rule: %q", got)
	}
	if n := w.count("SELECT count(*) FROM access_rules"); n != 2 {
		t.Fatalf("rules = %d, refusals must delete nothing", n)
	}
	if got := noticeKey(t, w.post(roomPath(group, "unblock"), "rule", strconv.FormatInt(rule, 10), "seen", seen)); got != "unblocked" {
		t.Fatalf("notice = %q", got)
	}
	if n := w.count("SELECT count(*) FROM access_rules"); n != 1 {
		t.Errorf("rules = %d, want only the allow rule", n)
	}
	after := w.get(roomPath(group)).Body.String()
	contains(t, after, "allowed by rule")
	lacks(t, after, "Unblock this chat")
	// Gone meanwhile.
	if got := noticeKey(t, w.post(roomPath(group, "unblock"), "rule", strconv.FormatInt(rule, 10), "seen", seen)); got != "rule_gone" {
		t.Errorf("gone: %q", got)
	}
}

func TestUnblock_NotOfferedWhenAnotherRuleBlocks(t *testing.T) {
	w := newWorld(t)
	w.addRoom(group, "group", "Team", alice, "Alice")
	w.exec("INSERT INTO access_rules (list, kind, value) VALUES ('allow', 'room', $1), ('deny', 'user', $2)", group, alice)
	body := w.get(roomPath(group)).Body.String()
	contains(t, body, "Kept shut by another rule", "rule #2", "/matrix/rules")
	lacks(t, body, "Unblock this chat", "This chat is blocked")
}

func TestReasonsAreWordsNotCodes(t *testing.T) {
	w := newWorld(t)
	w.addRequest(store.NewRoomRequest{Action: "open", Status: store.RequestPending, TargetKind: "matrix", Target: alice, DisplayName: "Zed"})
	w.exec("UPDATE room_requests SET status = 'failed', reason = 'some_new_code'")
	body := w.get("/matrix/requests").Body.String()
	contains(t, body, "no words for (code: some_new_code)")
	lacks(t, body, "Reason: ")
}
