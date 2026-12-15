package admin

import (
	"net/http"
	"testing"

	"github.com/szymonrychu/kagent-matrix-connector/internal/prompt"
)

func TestSettings_DefaultAgent(t *testing.T) {
	w := newWorld(t)
	body := w.get("/matrix/settings").Body.String()
	contains(t, body, "ns/helper", "ns/sleeper", "not ready")

	if got := noticeKey(t, w.post("/matrix/settings", "default_agent", agent1)); got != "saved" {
		t.Fatalf("notice = %q", got)
	}
	if n := w.count("SELECT count(*) FROM settings WHERE default_agent = $1", agent1); n != 1 {
		t.Error("default agent not stored")
	}
	for _, bad := range []string{"ns/nothere", "nonsense", "a/b/c"} {
		if got := noticeKey(t, w.post("/matrix/settings", "default_agent", bad)); got == "saved" {
			t.Errorf("%q was saved", bad)
		}
	}
	if n := w.count("SELECT count(*) FROM settings WHERE default_agent = $1", agent1); n != 1 {
		t.Error("a refused save changed the default agent")
	}
	w.post("/matrix/settings", "default_agent", "")
	if n := w.count("SELECT count(*) FROM settings WHERE default_agent IS NULL"); n != 1 {
		t.Error("default agent not cleared")
	}
}

func TestSettings_Preamble(t *testing.T) {
	w := newWorld(t)
	contains(t, w.get("/matrix/settings").Body.String(), "Messenger")
	if got := noticeKey(t, w.post("/matrix/settings", "preamble", "Global {{ .RoomID }}")); got != "preamble_saved" {
		t.Fatalf("notice = %q", got)
	}
	var pre string
	if err := w.pool.QueryRow(t.Context(), "SELECT preamble FROM settings").Scan(&pre); err != nil || pre != "Global {{ .RoomID }}" {
		t.Fatalf("stored = %q, %v", pre, err)
	}
	// A save that names only the agent keeps the preamble (and the other way round).
	w.post("/matrix/settings", "default_agent", agent1)
	if n := w.count("SELECT count(*) FROM settings WHERE preamble = 'Global {{ .RoomID }}'"); n != 1 {
		t.Error("the preamble changed with the agent")
	}
	if got := noticeKey(t, w.post("/matrix/settings", "preamble", "{{ .nope }}")); got != "rule_bad_template" {
		t.Errorf("bad template: %q", got)
	}
	if got := noticeKey(t, w.post("/matrix/settings", "preamble", "{{ if }}")); got != "rule_bad_template" {
		t.Errorf("broken template: %q", got)
	}
	if n := w.count("SELECT count(*) FROM settings WHERE preamble = 'Global {{ .RoomID }}'"); n != 1 {
		t.Error("a bad template was stored")
	}
	w.post("/matrix/settings", "preamble", "")
	if n := w.count("SELECT count(*) FROM settings WHERE preamble IS NULL"); n != 1 {
		t.Error("preamble not reset")
	}
	_ = prompt.DefaultPreamble
}

func TestSettings_AgentPermission(t *testing.T) {
	w := newWorld(t)
	rec := w.post("/matrix/agents/ns/helper/permission", "allow", "on")
	if got := noticeKey(t, rec); got != "permission_on" {
		t.Fatalf("notice = %q", got)
	}
	if n := w.count("SELECT count(*) FROM agent_permissions WHERE agent = 'ns/helper' AND may_request_rooms"); n != 1 {
		t.Fatal("permission not stored")
	}
	contains(t, w.get("/matrix/settings").Body.String(), "may ask for chats")
	if got := noticeKey(t, w.post("/matrix/agents/ns/helper/permission", "allow", "off")); got != "permission_off" {
		t.Errorf("notice = %q", got)
	}
	if n := w.count("SELECT count(*) FROM agent_permissions WHERE agent = 'ns/helper' AND NOT may_request_rooms"); n != 1 {
		t.Error("permission not withdrawn")
	}
	// An agent that does not exist cannot get the right; a malformed name or value changes nothing.
	for _, c := range [][2]string{{"/matrix/agents/ns/nothere/permission", "on"}, {"/matrix/agents/ns/helper/permission", "maybe"}, {"/matrix/agents/NS/Bad_Name/permission", "on"}} {
		rec := w.post(c[0], "allow", c[1])
		if got := noticeKey(t, rec); got == "permission_on" || got == "permission_off" {
			t.Errorf("%v: %q", c, got)
		}
	}
	if n := w.count("SELECT count(*) FROM agent_permissions"); n != 1 {
		t.Errorf("rows = %d", n)
	}
	// Taking the right away from an agent that is gone works; with kagent down nobody gets it.
	w.exec("INSERT INTO agent_permissions (agent, may_request_rooms) VALUES ('ns/gone', true)")
	if got := noticeKey(t, w.post("/matrix/agents/ns/gone/permission", "allow", "off")); got != "permission_off" {
		t.Errorf("gone agent: %q", got)
	}
	contains(t, w.get("/matrix/settings").Body.String(), "ns/gone")
	w.fk.Close()
	if got := noticeKey(t, w.post("/matrix/agents/ns/helper/permission", "allow", "on")); got != "agent_unavailable" {
		t.Errorf("kagent down: %q", got)
	}
	if rec := w.get("/matrix/settings"); rec.Code != http.StatusOK {
		t.Errorf("settings with kagent down: %d", rec.Code)
	}
}
