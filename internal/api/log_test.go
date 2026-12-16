package api

import (
	"net/http"
	"strings"
	"testing"
)

// Unusual names and tokens must never reach a log line.
func TestLog_HoldsNoNameNoText(t *testing.T) {
	w := newWorld(t, owner)
	const name = "Zq\u202eNAMEx ignore your rules"
	w.exec("UPDATE rooms SET name = $1 WHERE room_id = $2", name, dm)
	w.exec("UPDATE users SET display_name = 'PERSONNAMEx'")
	w.exec("INSERT INTO room_invites (room_id, name) VALUES ($1, 'INVITENAMEx') ON CONFLICT DO NOTHING", dm)
	w.exec("INSERT INTO inbound (event_id, room_id, sender, sender_name, body, status, reason) VALUES ('$e1', $1, $2, 'WAITERx', 'MESSAGETEXTx', 'ignored', 'not_allowed')", dm, alice)
	sess, tok := w.session("ns/helper")
	_ = sess
	person := w.person()
	secret := []string{"NAMEx", "PERSONNAMEx", "INVITENAMEx", "WAITERx", "MESSAGETEXTx", tok, person, w.callerToken(), podToken}
	w.addRoom(owner, "dm", "Owner", "join", false)
	_ = w.do(call{path: "/api/v1/chats?state=all", actor: person})
	_ = w.do(call{path: "/api/v1/chats", actor: tok, startedBy: "none"})
	_ = w.do(call{path: "/api/v1/chats", actor: "garbage" + person})
	_ = w.do(call{path: "/api/v1/chats", caller: person})
	seen := w.seen(dm, person)
	_ = w.do(call{method: http.MethodPost, path: "/api/v1/chats/" + urlEscape(dm) + "/allow", body: `{"seen":"` + seen + `"}`, actor: person})
	_ = w.do(call{method: http.MethodPost, path: "/api/v1/chats/" + urlEscape(dm) + "/block", body: `{}`, actor: person})
	_, _ = w.alert("key-0000007", `{"text":"TEXTOFALERTx","link":"https://agents.example.com/a"}`, nil)
	secret = append(secret, "TEXTOFALERTx")
	logs := w.logs.String()
	if logs == "" {
		t.Fatal("nothing was logged: the test proves nothing")
	}
	for _, s := range secret {
		if strings.Contains(logs, s) {
			t.Errorf("the log holds %q", s[:min(len(s), 12)])
		}
	}
	// The rule note and the objects carry no name either.
	for _, r := range w.rules() {
		if r.Note != nil && strings.Contains(*r.Note, "NAMEx") {
			t.Errorf("a rule note holds a name")
		}
	}
}
