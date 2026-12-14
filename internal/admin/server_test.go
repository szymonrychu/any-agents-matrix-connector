package admin

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

const wantPolicy = "default-src 'none'; style-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'"

func TestNoScript(t *testing.T) {
	w := newWorld(t)
	const evil = `<script>alert(1)</script>`
	const evilImg = `<img src=x onerror=alert(2)>`
	w.addRoom(group, "group", evil, alice, evil, bob, "Bob")
	w.addRoom(dm, "dm", "Chat", alice, evilImg)
	w.exec("INSERT INTO rooms (room_id, name, membership, inviter) VALUES ('!inv:example.com', $1, 'invite', $2)", evil, evilImg)
	w.addInbound(dm, alice, evilImg, evilImg, "ignored", "not_allowed")
	w.addInbound(group, bob, evil, evil, "handled", "")
	w.exec(`INSERT INTO access_rules (list, kind, value, note, preamble) VALUES ('deny', 'display_name', $1, $1, $1)`, evil)
	w.exec("INSERT INTO outbound (room_id, kind, event_type, body, txn_id, status) VALUES ($1, 'agent', 'm.room.message', $2, 'kmc-s1-0', 'sent')", dm, evil)
	w.exec("INSERT INTO room_requests (action, status, target_kind, target, display_name, agent) VALUES ('open', 'pending_confirmation', 'matrix', $1, $2, $2)", alice, evil)
	w.exec(`INSERT INTO room_requests (action, status, candidates) VALUES ('open', 'candidates', $1::jsonb)`,
		`[{"user_id":"@x:example.com","display_name":"<script>x</script>","facebook_id":null}]`)

	paths := []string{
		"/matrix/", "/matrix/rooms/" + url.PathEscape(group), "/matrix/rooms/" + url.PathEscape(dm), "/matrix/rooms/" + url.PathEscape("!inv:example.com"),
		"/matrix/rules", "/matrix/settings", "/matrix/messages", "/matrix/messages?room=" + url.QueryEscape(dm), "/matrix/people", "/matrix/requests",
	}
	for _, p := range paths {
		rec := w.get(p)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", p, rec.Code)
		}
		body := rec.Body.String()
		lacks(t, body, evil, evilImg, "<script", "<img")
		if got := rec.Header().Get("Content-Security-Policy"); got != wantPolicy {
			t.Errorf("GET %s: policy header %q", p, got)
		}
	}
	// Both texts are shown, escaped.
	contains(t, w.get("/matrix/messages").Body.String(), "&lt;img src=x onerror=alert(2)&gt;")
	if body := w.get("/matrix/").Body.String(); strings.Contains(strings.ToLower(body), "<script") || strings.Contains(strings.ToLower(body), "javascript:") {
		t.Error("the page carries script")
	}
}

func TestEveryResponseHasThePolicy(t *testing.T) {
	w := newWorld(t)
	w.addRoom(dm, "dm", "Chat", alice, "Alice")
	cases := []req{
		{path: "/matrix/"},
		{path: "/matrix/static/style.css"},
		{path: "/matrix/nope"},
		{path: "/matrix/rooms/" + url.PathEscape("!unknown:example.com")},
		{path: "/matrix/", noToken: true},
		{path: "/other"},
		{method: http.MethodPost, path: "/matrix/rules", form: url.Values{"list": {"x"}}},
		{method: http.MethodPost, path: "/matrix/rules", form: url.Values{"list": {"x"}}, header: http.Header{"Origin": {"https://evil.example.com"}}},
		{method: http.MethodDelete, path: "/matrix/rules"},
	}
	for _, c := range cases {
		rec := w.do(c)
		if got := rec.Header().Get("Content-Security-Policy"); got != wantPolicy {
			t.Errorf("%s %s (%d): policy header %q", c.method, c.path, rec.Code, got)
		}
		if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s %s: no nosniff", c.method, c.path)
		}
	}
}

func TestPost_OtherOriginRefused(t *testing.T) {
	w := newWorld(t)
	w.addRoom(group, "group", "Team", alice, "Alice")
	forms := map[string]url.Values{
		"/matrix/rules":                                {"list": {"allow"}, "kind": {"user"}, "value": {"@x:example.com"}},
		"/matrix/rooms/" + group + "/allow":            {"agent": {agent1}},
		"/matrix/rooms/" + group + "/settings":         {"paused": {"on"}},
		"/matrix/settings":                             {"default_agent": {agent1}},
		"/matrix/agents/ns/helper/permission":          {"allow": {"on"}},
		"/matrix/rooms/" + group + "/new-conversation": {},
	}
	headers := []http.Header{
		{"Sec-Fetch-Site": {"cross-site"}},
		{"Sec-Fetch-Site": {"same-site"}},
		{"Sec-Fetch-Site": {"none"}, "Origin": {"https://evil.example.com"}},
		{"Sec-Fetch-Site": {"same-origin"}, "Origin": {"https://evil.example.com"}},
		{"Origin": {"https://evil.example.com"}},
		{"Origin": {"null"}},
	}
	for path, form := range forms {
		for _, h := range headers {
			rec := w.do(req{method: http.MethodPost, path: path, form: form, header: h})
			if rec.Code != http.StatusForbidden {
				t.Errorf("POST %s %v = %d, want 403", path, h, rec.Code)
			}
		}
	}
	for table, want := range map[string]int{"access_rules": 0, "room_settings": 0, "agent_permissions": 0} {
		if n := w.count("SELECT count(*) FROM " + table); n != want {
			t.Errorf("%s has %d rows after refused posts, want %d", table, n, want)
		}
	}
	if s := w.count("SELECT count(*) FROM settings WHERE default_agent IS NOT NULL"); s != 0 {
		t.Error("the default agent was set")
	}
	// The same post from the page itself works.
	rec := w.do(req{method: http.MethodPost, path: "/matrix/rules", form: forms["/matrix/rules"], header: http.Header{"Origin": {"https://kagent.example.com"}, "Sec-Fetch-Site": {"same-origin"}}})
	if rec.Code != http.StatusSeeOther {
		t.Errorf("same origin = %d, want 303", rec.Code)
	}
}

func TestGet_ChangesNothing(t *testing.T) {
	w := newWorld(t)
	w.addRoom(group, "group", "Team", alice, "Alice")
	w.addRoom(dm, "dm", "Chat", bob, "Bob")
	w.addInbound(group, alice, "Alice", "hi", "ignored", "not_allowed")
	w.exec("INSERT INTO room_requests (action, status, target_kind, target, display_name) VALUES ('open', 'pending_confirmation', 'matrix', $1, 'Bob')", bob)
	snapshot := func() string {
		var s string
		err := w.pool.QueryRow(t.Context(), `SELECT concat_ws('|',
			(SELECT count(*) FROM access_rules), (SELECT count(*) FROM room_settings), (SELECT count(*) FROM settings WHERE default_agent IS NOT NULL OR preamble IS NOT NULL),
			(SELECT count(*) FROM agent_permissions), (SELECT count(*) FROM bindings), (SELECT string_agg(status, ',' ORDER BY id) FROM room_requests),
			(SELECT string_agg(status, ',' ORDER BY id) FROM inbound), (SELECT count(*) FROM outbound), (SELECT count(*) FROM runs),
			(SELECT string_agg(updated_at::text, ',' ORDER BY room_id) FROM rooms))`).Scan(&s)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	before := snapshot()
	for _, p := range []string{
		"/matrix/", "/matrix/rooms/" + url.PathEscape(group), "/matrix/rooms/" + url.PathEscape(dm), "/matrix/rules", "/matrix/settings",
		"/matrix/messages", "/matrix/people", "/matrix/requests", "/matrix/static/style.css",
		// A link that tries to do something.
		"/matrix/rooms/" + url.PathEscape(group) + "/allow?agent=" + agent1, "/matrix/rules?list=allow&kind=user&value=@x:example.com",
		"/matrix/requests/1/approve", "/matrix/rooms/" + url.PathEscape(group) + "/new-conversation",
	} {
		w.get(p)
		w.do(req{method: http.MethodHead, path: p})
	}
	if after := snapshot(); after != before {
		t.Errorf("GET changed the data:\nbefore %s\nafter  %s", before, after)
	}
}

func TestOnlyKnownMethods(t *testing.T) {
	w := newWorld(t)
	for _, m := range []string{http.MethodPut, http.MethodPatch, http.MethodDelete} {
		if rec := w.do(req{method: m, path: "/matrix/rules"}); rec.Code == http.StatusOK || rec.Code == http.StatusSeeOther {
			t.Errorf("%s /matrix/rules = %d", m, rec.Code)
		}
	}
}
