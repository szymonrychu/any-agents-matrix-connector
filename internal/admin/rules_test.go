package admin

import (
	"net/http"
	"strconv"
	"strings"
	"testing"
)

const roomX = "!x:example.com"

func (w *world) ruleID(list, kind, value string) int64 {
	w.t.Helper()
	for _, r := range w.rules() {
		if r.List == list && r.Kind == kind && r.Value == value {
			return r.ID
		}
	}
	w.t.Fatalf("rule %s %s %s: not found", list, kind, value)
	return 0
}

func TestRules_AddListDelete(t *testing.T) {
	w := newWorld(t)
	w.addRoom(roomX, "group", "Team X", alice, "Alice")
	contains(t, w.get("/matrix/rules").Body.String(), "No rules yet")

	rec := w.post("/matrix/rules", "list", "allow", "kind", "room", "value", " "+roomX+" ")
	if got := noticeKey(t, rec); got != "rule_added" {
		t.Fatalf("notice = %q", got)
	}
	id := w.ruleID("allow", "room", roomX)
	w.post("/matrix/rules", "list", "deny", "kind", "user", "value", bob, "note", "spam")
	body := w.get("/matrix/rules").Body.String()
	contains(t, body, roomX, bob, "spam", "Team X")

	// Looking and posting without the second step delete nothing.
	path := "/matrix/rules/" + strconv.FormatInt(id, 10) + "/delete"
	ask := w.get(path)
	if ask.Code != http.StatusOK {
		t.Fatalf("confirmation page = %d", ask.Code)
	}
	contains(t, ask.Body.String(), roomX, "Yes, delete the rule")
	if rec := w.post(path); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != path {
		t.Errorf("a post without confirm = %d %q, want 303 to the confirmation page", rec.Code, rec.Header().Get("Location"))
	}
	if n := w.countRuleID(id); n != 1 {
		t.Fatal("the rule was deleted without the second step")
	}
	if strings.Contains(w.get("/matrix/rules").Body.String(), `<form method="post" action="`+path) {
		t.Error("the list has a delete button of its own")
	}
	seen := seenOf(t, ask.Body.String())
	// The rule changed after the page was shown: refused.
	w.editRule(id, "edited")
	if got := noticeKey(t, w.post(path, "confirm", "yes", "seen", seen)); got != "rule_changed" {
		t.Errorf("a changed rule: notice = %q, want rule_changed", got)
	}
	if got := noticeKey(t, w.post(path, "confirm", "yes")); got != "rule_changed" {
		t.Errorf("no seen: notice = %q", got)
	}
	if n := w.countRuleID(id); n != 1 {
		t.Fatal("a changed rule was deleted")
	}
	seen = seenOf(t, w.get(path).Body.String())
	del := w.post(path, "confirm", "yes", "seen", seen)
	if got := noticeKey(t, del); got != "rule_deleted" {
		t.Errorf("notice = %q", got)
	}
	if n := w.countRuleID(id); n != 0 {
		t.Error("rule not deleted")
	}
	if got := noticeKey(t, w.post("/matrix/rules/99999/delete", "confirm", "yes", "seen", "x")); got != "rule_gone" {
		t.Errorf("unknown rule: notice = %q, want rule_gone", got)
	}
	if rec := w.post("/matrix/rules/abc/delete"); rec.Code != http.StatusNotFound && noticeKey(t, rec) != "rule_gone" {
		t.Errorf("bad id: %d", rec.Code)
	}
}

func TestRules_Invalid(t *testing.T) {
	w := newWorld(t)
	cases := []struct {
		name, key string
		kv        []string
	}{
		{"bad list", "rule_bad_list", []string{"list", "maybe", "kind", "room", "value", roomX}},
		{"bad kind", "rule_bad_kind", []string{"list", "allow", "kind", "colour", "value", "x"}},
		{"bad value", "rule_bad_value", []string{"list", "allow", "kind", "user", "value", "alice"}},
		{"empty value", "rule_bad_value", []string{"list", "allow", "kind", "room", "value", "  "}},
		{"display name cannot allow", "rule_bad_display_name", []string{"list", "allow", "kind", "display_name", "value", "Alice"}},
		{"missing fields", "rule_bad_list", nil},
		{"unknown preamble variable", "rule_bad_template", []string{"list", "deny", "kind", "user", "value", bob, "preamble", "{{ .nope }}"}},
		{"broken preamble", "rule_bad_template", []string{"list", "deny", "kind", "user", "value", bob, "preamble", "{{ if }}"}},
	}
	for _, c := range cases {
		if got := noticeKey(t, w.post("/matrix/rules", c.kv...)); got != c.key {
			t.Errorf("%s: notice = %q, want %q", c.name, got, c.key)
		}
	}
	if n := len(w.rules()); n != 0 {
		t.Errorf("invalid rules stored %d rows", n)
	}
	if got := noticeKey(t, w.post("/matrix/rules", "list", "deny", "kind", "display_name", "value", "Alice")); got != "rule_added" {
		t.Errorf("a display name deny rule: %q", got)
	}
}

func TestRules_Duplicate(t *testing.T) {
	w := newWorld(t)
	kv := []string{"list", "allow", "kind", "user", "value", alice}
	w.post("/matrix/rules", kv...)
	if got := noticeKey(t, w.post("/matrix/rules", kv...)); got != "rule_exists" {
		t.Errorf("notice = %q, want rule_exists", got)
	}
	if n := len(w.rules()); n != 1 {
		t.Errorf("rules = %d", n)
	}
}

func TestRules_ChangeAccess(t *testing.T) {
	w := newWorld(t)
	w.addRoom(roomX, "group", "Team X", alice, "Alice")
	contains(t, w.get("/matrix/rooms/"+roomX).Body.String(), "not allowed")
	w.post("/matrix/rules", "list", "allow", "kind", "room", "value", roomX)
	contains(t, w.get(roomPath(roomX)).Body.String(), "allowed by rule")
}

func TestRules_Preamble(t *testing.T) {
	w := newWorld(t)
	if got := noticeKey(t, w.post("/matrix/rules", "list", "allow", "kind", "room", "value", roomX, "preamble", "Hi {{ .RoomName }} from {{ .Sender }}")); got != "rule_added" {
		t.Fatal(got)
	}
	id := strconv.FormatInt(w.ruleID("allow", "room", roomX), 10)
	contains(t, w.get("/matrix/rules").Body.String(), "Hi {{ .RoomName }}")

	if got := noticeKey(t, w.post("/matrix/rules/"+id+"/preamble", "preamble", "Hello {{ .Sender }}")); got != "preamble_saved" {
		t.Errorf("notice = %q", got)
	}
	if got := noticeKey(t, w.post("/matrix/rules/"+id+"/preamble", "preamble", "{{ .nope }}")); got != "rule_bad_template" {
		t.Errorf("bad variable: %q", got)
	}
	ruleID, _ := strconv.ParseInt(id, 10, 64)
	rule, found := w.ruleByID(ruleID)
	if pre := rule.Preamble; !found || pre == nil || *pre != "Hello {{ .Sender }}" {
		t.Errorf("stored preamble = %v, %v (a refused save must keep the old one)", pre, found)
	}
	w.post("/matrix/rules/"+id+"/preamble", "preamble", "")
	if rule, found := w.ruleByID(ruleID); !found || rule.Preamble != nil {
		t.Errorf("cleared preamble = %v, %v", rule.Preamble, found)
	}
	if got := noticeKey(t, w.post("/matrix/rules/99999/preamble", "preamble", "x")); got != "rule_gone" {
		t.Errorf("unknown rule: %q", got)
	}
}
