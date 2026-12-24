package tools_test

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/prompt"
)

var sectionKeys = []string{"preferences", "requests", "work-in-progress", "provided-information", "repeatable-workflows"}

func notesWorld(t *testing.T, mutate ...func(*configTools)) (*world, string) {
	t.Helper()
	w := newWorld(t, mutate...)
	session := w.session("a")
	home(w, roomA)
	w.bind(roomA, session)
	return w, "a"
}

func put(w *world, token, section, body string, version int) answer {
	return w.call(token, "chat_notes_update", map[string]any{"section": section, "body": body, "expected_version": version})
}

func versions(a answer) map[string]int {
	out := map[string]int{}
	for _, s := range a.Data["sections"].([]any) {
		m := s.(map[string]any)
		out[str(m, "key")] = int(m["version"].(float64))
	}
	return out
}

func TestNotes_UnboundSessionRefused(t *testing.T) {
	w := newWorld(t)
	w.session("a")
	refused(t, w.call("a", "chat_notes_get", nil), "room_unbound")
	a := put(w, "a", "requests", "x", 0)
	refused(t, a, "room_unbound")
	if a.Message != "this session is not bound to a chat room" || w.count("room_note_sections") != 0 {
		t.Errorf("answer = %+v", a)
	}
}

func TestNotes_WholeAndBySection(t *testing.T) {
	w, token := notesWorld(t)
	empty := w.call(token, "chat_notes_get", nil)
	if str(empty.Data, "room_id") != roomA || str(empty.Data, "body") != "" || empty.Data["chars"] != 0.0 ||
		empty.Data["max_chars"] != 20000.0 || empty.Data["section_max_chars"] != 4000.0 || str(empty.Data, "rule") != prompt.MemoryRule {
		t.Errorf("empty notes = %v", empty.Data)
	}
	titles := []string{"Preferences", "Requests", "Work in progress", "Provided information", "Repeatable workflows"}
	for n, s := range empty.Data["sections"].([]any) {
		m := s.(map[string]any)
		if str(m, "key") != sectionKeys[n] || str(m, "title") != titles[n] || m["version"] != 0.0 || m["chars"] != 0.0 || m["inject"] != (n < 3) || m["updated_at"] != nil {
			t.Errorf("section %d = %v", n, m)
		}
	}
	put(w, token, "provided-information", "deck A", 0)
	put(w, token, "preferences", "- tea", 0)
	written := put(w, token, "requests", "", 0)
	whole := w.call(token, "chat_notes_get", nil)
	if written.Text != whole.Text {
		t.Errorf("update answered %s, get %s", written.Text, whole.Text)
	}
	if got := str(whole.Data, "body"); got != "## Preferences\n- tea\n\n## Provided information\ndeck A" {
		t.Errorf("body = %q", got)
	}
	if whole.Data["chars"] != float64(len("- tea")+len("deck A")) {
		t.Errorf("chars = %v", whole.Data["chars"])
	}
	want := map[string]int{"preferences": 1, "requests": 1, "work-in-progress": 0, "provided-information": 1, "repeatable-workflows": 0}
	if fmt.Sprint(versions(whole)) != fmt.Sprint(want) {
		t.Errorf("versions = %v", versions(whole))
	}
	one := w.call(token, "chat_notes_get", map[string]any{"section": "provided-information"})
	sections := one.Data["sections"].([]any)
	if str(one.Data, "body") != "## Provided information\ndeck A" || len(sections) != 1 || sections[0].(map[string]any)["chars"] != 6.0 ||
		one.Data["chars"] != whole.Data["chars"] || one.Data["max_chars"] != 20000.0 {
		t.Errorf("one section = %v", one.Data)
	}
	if bad := w.call(token, "chat_notes_get", map[string]any{"section": "decks"}); !bad.IsError {
		t.Errorf("unknown section: %+v", bad)
	}
}

func TestNotes_RuleOverride(t *testing.T) {
	w, token := notesWorld(t, func(c *configTools) { c.Limits.Turns.MemoryRule = "R" })
	if got := str(w.call(token, "chat_notes_get", nil).Data, "rule"); got != "R" {
		t.Errorf("rule = %q", got)
	}
}

func TestNotes_IsolatedBetweenRooms(t *testing.T) {
	w, a := notesWorld(t)
	other := w.session("b")
	home(w, roomB)
	w.bind(roomB, other)
	put(w, a, "requests", "secret of A", 0)
	got := w.call("b", "chat_notes_get", nil)
	if str(got.Data, "room_id") != roomB || str(got.Data, "body") != "" || versions(got)["requests"] != 0 {
		t.Errorf("B reads %v", got.Data)
	}
	if r := put(w, "b", "requests", "B writes", 0); str(r.Data, "room_id") != roomB {
		t.Errorf("B wrote %v", r.Data)
	}
	if str(w.call(a, "chat_notes_get", nil).Data, "body") != "## Requests\nsecret of A" {
		t.Error("A's notes changed")
	}
	if rows := w.stored("SELECT room_id || ':' || body FROM room_note_sections ORDER BY 1"); fmt.Sprint(rows) != "["+roomA+":secret of A "+roomB+":B writes]" {
		t.Errorf("rows = %v", rows)
	}
}

func TestNotes_FollowRebinding(t *testing.T) {
	w, a := notesWorld(t)
	put(w, a, "requests", "room one notes", 0)
	if _, err := w.pool.Exec(t.Context(), "UPDATE bindings SET released_at = now(), release_reason = 'test'"); err != nil {
		t.Fatal(err)
	}
	c := w.session("c")
	w.bind(roomA, c)
	got := w.call("c", "chat_notes_get", nil)
	if str(got.Data, "body") != "## Requests\nroom one notes" || versions(got)["requests"] != 1 {
		t.Errorf("new session reads %v", got.Data)
	}
	refused(t, w.call(a, "chat_notes_get", nil), "room_unbound")
	refused(t, put(w, a, "requests", "stale", 1), "room_unbound")
}

func TestNotes_UpdateBumpsOnlyThatSection(t *testing.T) {
	w, token := notesWorld(t)
	put(w, token, "preferences", "- tea", 0)
	put(w, token, "requests", "- fix deck", 0)
	got := put(w, token, "requests", "- fix deck\n- buy sleeves", 1)
	if got.IsError {
		t.Fatalf("%+v", got)
	}
	want := map[string]int{"preferences": 1, "requests": 2, "work-in-progress": 0, "provided-information": 0, "repeatable-workflows": 0}
	if fmt.Sprint(versions(got)) != fmt.Sprint(want) {
		t.Errorf("versions = %v", versions(got))
	}
	for _, s := range got.Data["sections"].([]any) {
		m := s.(map[string]any)
		if str(m, "key") == "requests" && (str(m, "body") != "- fix deck\n- buy sleeves" || m["updated_at"] == nil) {
			t.Errorf("requests = %v", m)
		}
	}
}

func TestNotes_Caps(t *testing.T) {
	small := func(c *configTools) { c.Limits.Notes.MaxChars, c.Limits.Notes.SectionMaxChars = 150, 100 }
	for _, c := range []struct{ body, code, message string }{
		{strings.Repeat("x", 101), "section_too_large", "section requests: at most 100 characters, got 101"},
		{strings.Repeat("x", 100), "notes_too_large", "all sections: at most 150 characters, got 190"},
	} {
		w, token := notesWorld(t, small)
		if put(w, token, "preferences", strings.Repeat("p", 90), 0).IsError {
			t.Fatal("the first section was refused")
		}
		a := put(w, token, "requests", c.body, 0)
		refused(t, a, c.code)
		if a.Message != c.message {
			t.Errorf("message = %q, want %q", a.Message, c.message)
		}
		if versions(w.call(token, "chat_notes_get", nil))["requests"] != 0 {
			t.Error("a refused write stored the section")
		}
	}
}

func TestNotes_CapCountsCodePoints(t *testing.T) {
	w, token := notesWorld(t, func(c *configTools) { c.Limits.Notes.MaxChars, c.Limits.Notes.SectionMaxChars = 150, 100 })
	got := put(w, token, "requests", strings.Repeat("\U0001f600", 100), 0)
	if got.IsError || got.Data["chars"] != 100.0 {
		t.Errorf("answer = %+v", got)
	}
}

func TestNotes_StaleVersionConflicts(t *testing.T) {
	w, token := notesWorld(t)
	put(w, token, "requests", "one", 0)
	put(w, token, "requests", "two", 1)
	put(w, token, "preferences", "tea", 0)
	a := put(w, token, "requests", "three", 1)
	refused(t, a, "version_conflict")
	if a.Message != "changed since version 1; current version is 2: re-read and merge" || a.Data["current_version"] != 2.0 {
		t.Errorf("answer = %+v", a)
	}
	refused(t, put(w, token, "requests", "again", 0), "version_conflict")
	if put(w, token, "preferences", "coffee", 1).IsError {
		t.Error("the other section was refused for the conflict of this one")
	}
	got := w.call(token, "chat_notes_get", nil)
	if str(got.Data, "body") != "## Preferences\ncoffee\n\n## Requests\ntwo" {
		t.Errorf("body = %q", str(got.Data, "body"))
	}
}

func TestNotes_ConcurrentUpdatesRespectTheTotalCap(t *testing.T) {
	w, token := notesWorld(t, func(c *configTools) { c.Limits.Notes.MaxChars, c.Limits.Notes.SectionMaxChars = 150, 100 })
	var wg sync.WaitGroup
	results := make([]answer, 2)
	for n, section := range []string{"preferences", "requests"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[n] = put(w, token, section, strings.Repeat("x", 100), 0)
		}()
	}
	wg.Wait()
	failed := 0
	for _, r := range results {
		if r.IsError {
			failed++
			refused(t, r, "notes_too_large")
		}
	}
	if failed != 1 || w.call(token, "chat_notes_get", nil).Data["chars"] != 100.0 {
		t.Errorf("failed = %d, results = %+v", failed, results)
	}
}

func TestNotes_Validation(t *testing.T) {
	w, token := notesWorld(t)
	for _, args := range []map[string]any{
		{"section": "requests", "body": "x"},
		{"section": "requests", "expected_version": 0},
		{"section": "requests", "body": "x", "expected_version": -1},
		{"section": "requests", "body": "x", "expected_version": 0, "room": roomA},
		{"section": "requests", "body": 5, "expected_version": 0},
		{"section": "decks", "body": "x", "expected_version": 0},
	} {
		if a := w.call(token, "chat_notes_update", args); !a.IsError {
			t.Errorf("%v was accepted: %+v", args, a)
		}
	}
	if w.call(token, "chat_notes_get", nil).Data["chars"] != 0.0 {
		t.Error("an invalid call stored notes")
	}
}

// Writing notes follows the rules of sending: a denied room and an ended turn (R48) refuse it,
// reading stays open.
func TestNotes_UpdateFollowsSendRules(t *testing.T) {
	w, token := notesWorld(t)
	session := w.auth.callers[token].SessionID
	w.policy.deny[roomA] = true
	refused(t, put(w, token, "requests", "x", 0), "room_not_allowed")
	if a := w.call(token, "chat_notes_get", nil); a.IsError {
		t.Errorf("reading refused: %+v", a)
	}
	w.policy.mu.Lock()
	delete(w.policy.deny, roomA)
	w.policy.mu.Unlock()
	w.run(roomA, session, "failed", "timeout")
	refused(t, put(w, token, "requests", "x", 0), "turn_ended")
	if w.count("room_note_sections") != 0 {
		t.Errorf("%d sections written", w.count("room_note_sections"))
	}
	w.run(roomA, session, "done", "")
	if a := put(w, token, "requests", "x", 0); a.IsError {
		t.Errorf("after a completed run: %+v", a)
	}
}
