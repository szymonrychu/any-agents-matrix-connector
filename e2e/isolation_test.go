package e2e

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/kagent/fakekagent"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

// TestE2E_Isolation: two rooms, two sessions of one agent, at the same time. Each turn writes a
// note, reads the history, uploads a file and posts what it read; no text, note or file of one
// room appears in the other, and a session cannot post into the other room.
func TestE2E_Isolation(t *testing.T) {
	r := newRig(t)
	words := map[string]string{roomA: "alpha", roomB: "bravo"}
	r.dm(roomA, alice, "Alice")
	r.dm(roomB, bob, "Bob")
	for room := range words {
		r.allow(room)
		if err := r.sets.PatchRoom(t.Context(), room, store.RoomSettingsPatch{AgentsMaySendFiles: store.Put(true)}, nil); err != nil {
			t.Fatal(err)
		}
	}
	var mu sync.Mutex
	started := 0
	both := make(chan struct{})
	crossed := map[string]string{}
	r.fk.OnTurn(func(tn fakekagent.Turn) {
		word := "alpha"
		if strings.Contains(tn.Text, "bravo") {
			word = "bravo"
		}
		other := map[string]string{"alpha": roomB, "bravo": roomA}[word]
		mu.Lock()
		if started++; started == 2 {
			close(both)
		}
		mu.Unlock()
		select { // both turns run at the same time
		case <-both:
		case <-time.After(wait):
			t.Errorf("the turns did not run at the same time")
			return
		}
		if code := refusalCode(t, tn, "chat_notes_update", map[string]any{"section": "preferences", "body": "note " + word, "expected_version": 0}); code != "" {
			t.Errorf("notes update of %s: %s", word, code)
		}
		notes := resultText(callTool(tn, "chat_notes_get", map[string]any{}))
		history := resultText(callTool(tn, "chat_history", map[string]any{}))
		up := callTool(tn, "chat_upload", map[string]any{"name": "file-" + word + ".txt", "size": len("file " + word)})
		var address struct {
			FileID string `json:"file_id"`
			URL    string `json:"url"`
		}
		if up == nil || up.IsError || json.Unmarshal([]byte(resultText(up)), &address) != nil {
			t.Errorf("chat_upload of %s: %s", word, resultText(up))
			return
		}
		req, _ := http.NewRequest(http.MethodPut, address.URL, bytes.NewReader([]byte("file "+word))) //nolint:noctx // test
		req.Header.Set("Authorization", "Bearer "+r.fk.ActorJWT(tn.Session, "any-agents-matrix-connector"))
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Errorf("PUT of %s: %v %v", word, err, resp)
			return
		}
		_ = resp.Body.Close()
		sendOK(t, tn, map[string]any{"text": "notes: " + notes + " history: " + history})
		sendOK(t, tn, map[string]any{"file_ids": []string{address.FileID}})
		mu.Lock()
		crossed[word] = refusalCode(t, tn, "chat_send", map[string]any{"text": "into the other room " + word, "room_id": other})
		mu.Unlock()
	})
	r.waitReady(r.serve(nil))
	r.hs.Post(roomA, alice, text("alpha secret"))
	r.hs.Post(roomB, bob, text("bravo secret"))
	waitFor(t, "both turns", func() bool {
		return len(r.fk.Sessions()) == 2 && r.settled() && len(r.hs.Sent(roomA)) == 2 && len(r.hs.Sent(roomB)) == 2
	})

	for room, word := range words {
		foreign := "bravo"
		if word == "bravo" {
			foreign = "alpha"
		}
		for _, e := range r.hs.Events(room) {
			if e.Sender != r.hs.UserID || e.StateKey != nil {
				continue
			}
			body, _ := json.Marshal(e.Content)
			if strings.Contains(string(body), foreign) {
				t.Errorf("room %s shows %q: %s", word, foreign, body)
			}
			if !strings.Contains(string(body), word) {
				t.Errorf("room %s got a post without its own word: %s", word, body)
			}
		}
		notes := scalar[string](t, r.pool, "SELECT string_agg(body, ' ') FROM room_note_sections WHERE room_id = $1", room)
		if notes != "note "+word {
			t.Errorf("notes of %s = %q", word, notes)
		}
		if crossed[word] == "" {
			t.Errorf("session of %s posted into the other room", word)
		}
	}
	for _, u := range r.hs.Uploads() {
		if !strings.HasPrefix(u.Filename, "file-") || string(u.Data) != "file "+strings.TrimSuffix(strings.TrimPrefix(u.Filename, "file-"), ".txt") {
			t.Errorf("upload %s holds %q", u.Filename, u.Data)
		}
	}
	if n := scalar[int](t, r.pool, "SELECT count(*) FROM bindings WHERE released_at IS NULL"); n != 2 {
		t.Errorf("%d active bindings, want 2", n)
	}
}
