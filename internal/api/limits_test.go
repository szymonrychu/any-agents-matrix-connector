package api

import (
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func (w *world) allowAs(room, actor, startedBy string) *httpResult {
	w.t.Helper()
	seen := w.seen(room, actor2(w, actor, startedBy))
	rec := w.do(call{method: http.MethodPost, path: "/api/v1/chats/" + urlEscape(room) + "/allow", body: `{"seen":"` + seen + `"}`, actor: actor, startedBy: startedBy})
	return &httpResult{rec.Code, rec.Body.String()}
}

type httpResult struct {
	code int
	body string
}

// actor2 reads with a person's token so that the read itself never fails the test.
func actor2(w *world, _, _ string) string { return w.person() }

func (w *world) bind(room string, session uuid.UUID, released bool) {
	w.t.Helper()
	w.exec("INSERT INTO runs (room_id, agent, kind, status, session_id, finished_at) VALUES ($1, 'ns/helper', 'first', 'done', $2, now())", room, session)
	if released {
		w.exec("INSERT INTO bindings (room_id, session_id, agent, origin, run_id, released_at, release_reason) VALUES ($1, $2, 'ns/helper', 'inbound', 1, now(), 'new_conversation')", room, session)
		return
	}
	w.exec("INSERT INTO bindings (room_id, session_id, agent, origin, run_id) VALUES ($1, $2, 'ns/helper', 'inbound', 1)", room, session)
}

func TestLimits_SessionMayNotAllow(t *testing.T) {
	w := newWorld(t, owner)
	w.addRoom(other, "dm", "Other", "join", false)
	mine, tok := w.session("ns/helper")
	parent, _ := w.session("ns/helper")
	pid := parent.String()
	bad := map[string]func(){
		"serves another chat":                          func() { w.bind(other, mine, false) },
		"has served another chat (released)":           func() { w.bind(other, mine, true) },
		"the starting session serves another chat":     func() { w.bind(other, parent, false) },
		"the starting session has served another chat": func() { w.bind(other, parent, true) },
		"made a request about the chat": func() {
			w.exec("INSERT INTO room_requests (action, status, room_id, session_id, agent) VALUES ('invite', 'done', $1, $2, 'ns/helper')", dm, mine)
		},
		"its agent made a request about the chat": func() {
			w.exec("INSERT INTO room_requests (action, status, room_id, session_id, agent) VALUES ('invite', 'done', $1, $2, 'ns/helper')", dm, uuid.New())
		},
		"the starting session made a request about the chat": func() {
			w.exec("INSERT INTO room_requests (action, status, room_id, session_id, agent) VALUES ('invite', 'done', $1, $2, 'ns/other')", dm, parent)
		},
	}
	for name, setup := range bad {
		w.exec("DELETE FROM bindings")
		w.exec("DELETE FROM runs")
		w.exec("DELETE FROM room_requests")
		setup()
		if res := w.allowAs(dm, tok, pid); res.code != http.StatusForbidden || !strings.Contains(res.body, "actor_not_allowed") {
			t.Errorf("%s: %d %s", name, res.code, res.body)
		}
	}
	if n := len(w.rules()); n != 0 {
		t.Fatalf("%d rules written", n)
	}
	// Refused: a malformed id in the list, never skipped.
	w.exec("DELETE FROM bindings")
	w.exec("DELETE FROM runs")
	w.exec("DELETE FROM room_requests")
	if res := w.allowAs(dm, tok, pid+",nonsense"); res.code != http.StatusBadRequest {
		t.Errorf("malformed id: %d %s", res.code, res.body)
	}
}

func TestLimits_OwnerRoomIsTheOnlyException(t *testing.T) {
	w := newWorld(t, owner)
	w.addRoom(owner, "dm", "Owner", "join", false)
	s, tok := w.session("ns/helper")
	w.bind(owner, s, false)
	if res := w.allowAs(dm, tok, "none"); res.code != http.StatusOK {
		t.Fatalf("a session that serves only the owner's room: %d %s", res.code, res.body)
	}
	// Without an owner room there is no exception.
	w2 := newWorld(t, "")
	w2.addRoom(owner, "dm", "Owner", "join", false)
	s2, tok2 := w2.session("ns/helper")
	w2.bind(owner, s2, false)
	if res := w2.allowAs(dm, tok2, "none"); res.code != http.StatusForbidden {
		t.Fatalf("no owner room set: %d %s", res.code, res.body)
	}
}

func TestLimits_ApproveOwnRequestAndPersonsAreFree(t *testing.T) {
	w := newWorld(t, owner)
	s, tok := w.session("ns/helper")
	mk := func(session any, agent any) int64 {
		var id int64
		if err := w.pool.QueryRow(t.Context(), "INSERT INTO room_requests (action, status, target_kind, target, session_id, agent) VALUES ('open', 'pending_confirmation', 'matrix', $1, $2, $3) RETURNING id", alice, session, agent).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	approve := func(id int64, actor, startedBy string) int {
		rec := w.do(call{path: "/api/v1/requests/" + itoa(id), actor: w.person()})
		seen := decode(t, rec)["seen"].(string)
		return w.do(call{method: http.MethodPost, path: "/api/v1/requests/" + itoa(id) + "/approve", body: `{"seen":"` + seen + `"}`, actor: actor, startedBy: startedBy}).Code
	}
	if code := approve(mk(s, "ns/helper"), tok, "none"); code != http.StatusForbidden {
		t.Errorf("own request: %d", code)
	}
	if code := approve(mk(uuid.New(), "ns/helper"), tok, "none"); code != http.StatusForbidden {
		t.Errorf("request of the same agent: %d", code)
	}
	if code := approve(mk(nil, nil), tok, "none"); code != http.StatusForbidden {
		t.Errorf("request that does not say who made it: %d", code)
	}
	if code := approve(mk(uuid.New(), "ns/other"), tok, "none"); code != http.StatusOK {
		t.Errorf("request of somebody else: %d", code)
	}
	if code := approve(mk(s, "ns/helper"), w.person(), ""); code != http.StatusOK {
		t.Errorf("a person approves any request: %d", code)
	}
}
