package tools_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/tools"
)

const callBody = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"chat_send","arguments":{"text":"x","room_id":"` + roomA + `"}}}`

func post(t *testing.T, w *world, authorization string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, w.srv.URL+"/mcp", strings.NewReader(callBody))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func TestAuth(t *testing.T) {
	w := newWorld(t)
	w.session("good")
	open(w, roomA)
	for name, header := range map[string]string{
		"no token":           "",
		"not a bearer":       "Basic Zm9vOmJhcg==",
		"unknown or expired": "Bearer eyJhbGciOiJub25lIn0.eyJleHAiOjF9.",
		"wrong audience":     "Bearer wrong.audience.token",
		"deleted session":    "Bearer deleted-session",
	} {
		t.Run(name, func(t *testing.T) {
			resp := post(t, w, header)
			if resp.StatusCode != http.StatusUnauthorized {
				t.Errorf("status = %d, want 401", resp.StatusCode)
			}
			if w.count("sends")+w.count("outbound")+w.count("bindings") != 0 {
				t.Error("a refused caller changed the database")
			}
		})
	}
}

func TestAuth_KagentDown(t *testing.T) {
	w := newWorld(t)
	w.session("good")
	w.auth.down = true
	resp := post(t, w, "Bearer good")
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", resp.StatusCode)
	}
	if w.count("sends") != 0 {
		t.Error("a call went through while kagent was down")
	}
}

func TestAuth_AuthorizationIsPassedUnchanged(t *testing.T) {
	w := newWorld(t)
	w.session("a.b.c")
	open(w, roomA)
	resp := post(t, w, "Bearer a.b.c")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if got := w.auth.seen; len(got) != 1 || got[0] != "Bearer a.b.c" {
		t.Errorf("authenticator saw %q", got)
	}
	if w.count("sends") != 1 {
		t.Errorf("sends = %d", w.count("sends"))
	}
}

func TestIsolation(t *testing.T) {
	cases := []struct {
		name string
		tool string
		args func(b fixture) map[string]any
		code string // the refusal, empty when the call is allowed
	}{
		{"reply to a message of B", "chat_send", func(b fixture) map[string]any { return map[string]any{"text": "x", "reply_to": b.message} }, "bad_reference"},
		{"reply to a sent message of B", "chat_send", func(b fixture) map[string]any { return map[string]any{"text": "x", "reply_to": b.sent} }, "bad_reference"},
		{"send naming room B", "chat_send", func(b fixture) map[string]any { return map[string]any{"text": "x", "room_id": roomB} }, "room_bound"},
		{"react to a message of B", "chat_react", func(b fixture) map[string]any { return map[string]any{"to": b.message, "key": "\U0001f44d"} }, "bad_reference"},
		{"react to a sent message of B", "chat_react", func(b fixture) map[string]any { return map[string]any{"to": b.sent, "key": "\U0001f44d"} }, "bad_reference"},
		{"send a file of B", "chat_send", func(b fixture) map[string]any { return map[string]any{"text": "x", "file_ids": []string{b.file}} }, "file_not_found"},
		{"read notes", "chat_notes_get", func(fixture) map[string]any { return map[string]any{} }, ""},
		{"read one section", "chat_notes_get", func(fixture) map[string]any { return map[string]any{"section": "requests"} }, ""},
		{"write notes", "chat_notes_update", func(fixture) map[string]any {
			return map[string]any{"section": "requests", "body": "A writes", "expected_version": 0}
		}, ""},
		{"list rooms", "chat_rooms", func(fixture) map[string]any { return map[string]any{} }, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t)
			a, b := w.session("a"), w.session("b")
			home(w, roomA)
			home(w, roomB)
			w.bind(roomA, a)
			w.bind(roomB, b)
			fx := fixture{message: firstInbound(w, roomB)}
			fx.sent, _ = w.sentSend(roomB, b)
			fx.file = w.upload(b, "b.txt")
			if _, err := w.pool.Exec(t.Context(), "INSERT INTO room_note_sections (room_id, section, body, version) VALUES ($1, 'requests', 'secret of B', 3)", roomB); err != nil {
				t.Fatal(err)
			}
			sendsBefore := w.count("sends")
			got := w.call("a", c.tool, c.args(fx))
			if c.code != "" {
				refused(t, got, c.code)
				if w.count("sends") != sendsBefore || w.count("outbound") != 0 {
					t.Error("a refused call stored something")
				}
			} else if got.IsError {
				t.Fatalf("answer = %+v", got)
			}
			for _, leak := range []string{roomB, "secret of B", fx.message, fx.sent} {
				if strings.Contains(got.Text, leak) {
					t.Errorf("the answer holds %q of B: %s", leak, got.Text)
				}
			}
			if rows := w.stored("SELECT body || ':' || version FROM room_note_sections WHERE room_id = $1", roomB); len(rows) != 1 || rows[0] != "secret of B:3" {
				t.Errorf("notes of B = %v", rows)
			}
			if rows := w.stored("SELECT room_id FROM sends WHERE session_id = $1", a.String()); len(rows) > 0 {
				for _, r := range rows {
					if r != roomA {
						t.Errorf("a send of A went to %s", r)
					}
				}
			}
			if c.tool == "chat_notes_update" {
				if rows := w.stored("SELECT body FROM room_note_sections WHERE room_id = $1", roomA); len(rows) != 1 || rows[0] != "A writes" {
					t.Errorf("notes of A = %v", rows)
				}
			}
		})
	}
}

type fixture struct{ message, sent, file string }

var _ = store.Put[bool]

// pathModule serves one path of its own and remembers what it saw.
type pathModule struct {
	called int
	caller contract.Caller
	ok     bool
	n      int64
}

func (m *pathModule) Register(_ *mcp.Server, mux *http.ServeMux) {
	mux.HandleFunc("PUT /files/{token}", func(_ http.ResponseWriter, r *http.Request) {
		m.called++
		m.caller, m.ok = contract.CallerFrom(r.Context())
		m.n, _ = io.Copy(io.Discard, r.Body)
	})
}

func TestModulePathsAreAuthenticated(t *testing.T) {
	w := newWorld(t)
	session := w.session("good")
	m := &pathModule{}
	srv := httptest.NewServer(tools.NewServer(w.auth, m))
	t.Cleanup(srv.Close)
	put := func(url, authorization string, body io.Reader) *http.Response {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, url, body)
		if err != nil {
			t.Fatal(err)
		}
		if authorization != "" {
			req.Header.Set("Authorization", authorization)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp
	}
	resp := put(srv.URL+"/files/tok", "", strings.NewReader("x"))
	text, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusUnauthorized || m.called != 0 || !strings.Contains(string(text), "Authorization header") {
		t.Errorf("no login: status %d, called %d, body %q", resp.StatusCode, m.called, text)
	}
	if resp := put(srv.URL+"/nobody/registered", "", strings.NewReader("x")); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("unregistered path without login = %d, want 401", resp.StatusCode)
	}
	if resp := put(srv.URL+"/files/tok", "Bearer wrong", strings.NewReader("x")); resp.StatusCode != http.StatusUnauthorized || m.called != 0 {
		t.Errorf("wrong login: status %d, called %d", resp.StatusCode, m.called)
	}
	w.auth.down = true
	if resp := put(srv.URL+"/files/tok", "Bearer good", strings.NewReader("x")); resp.StatusCode != http.StatusServiceUnavailable || m.called != 0 {
		t.Errorf("auth down: status %d, called %d", resp.StatusCode, m.called)
	}
	w.auth.down = false
	const size = 25 << 20
	resp = put(srv.URL+"/files/tok", "Bearer good", io.LimitReader(zeros{}, size))
	if resp.StatusCode != http.StatusOK || m.called != 1 || !m.ok || m.caller.SessionID != session || m.n != size {
		t.Errorf("valid login: status %d, called %d, caller ok %v session match %v, body bytes %d", resp.StatusCode, m.called, m.ok, m.caller.SessionID == session, m.n)
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }
