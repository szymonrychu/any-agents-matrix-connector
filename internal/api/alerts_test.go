package api

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/history"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

const alertBody = `{"text":"An agent waits for your approval.","link":"https://agents.example.com/approvals/42"}`

func (w *world) alert(key, body string, h http.Header) (int, map[string]any) {
	w.t.Helper()
	hd := http.Header{"Idempotency-Key": {key}}
	for k, v := range h {
		hd[k] = v
	}
	rec := w.do(call{method: http.MethodPost, path: "/api/v1/alerts", body: body, header: hd})
	m := map[string]any{}
	_ = decodeInto(rec.Body.Bytes(), &m)
	return rec.Code, m
}

func TestAlerts_SameKeyPostsOnce(t *testing.T) {
	w := newWorld(t, owner)
	w.addRoom(owner, "dm", "Owner", "join", false)
	code, first := w.alert("key-0000001", alertBody, nil)
	if code != 200 || first["state"] != "Queued" {
		t.Fatalf("%d %v", code, first)
	}
	code, again := w.alert("key-0000001", alertBody, nil)
	if code != 200 || again["id"] != first["id"] {
		t.Fatalf("repeat: %d %v", code, again)
	}
	if code, _ := w.alert("key-0000001", strings.Replace(alertBody, "waits", "waited", 1), nil); code != http.StatusConflict {
		t.Fatalf("same key, other body: %d", code)
	}
	if n := w.count("SELECT count(*) FROM outbound WHERE room_id = $1", owner); n != 1 {
		t.Fatalf("%d messages queued, want 1", n)
	}
	// A restart builds the handler again; the key is in the database.
	w.build()
	if _, again := w.alert("key-0000001", alertBody, nil); again["id"] != first["id"] {
		t.Fatalf("after restart: %v", again)
	}
	if n := w.count("SELECT count(*) FROM outbound WHERE room_id = $1", owner); n != 1 {
		t.Fatalf("%d messages after restart", n)
	}
}

func TestAlerts_TwoCallsAtOnce(t *testing.T) {
	w := newWorld(t, owner)
	w.addRoom(owner, "dm", "Owner", "join", false)
	var wg sync.WaitGroup
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if code, _ := w.alert("key-0000002", alertBody, nil); code != 200 {
				t.Errorf("status %d", code)
			}
		}()
	}
	wg.Wait()
	if n := w.count("SELECT count(*) FROM alerts"); n != 1 {
		t.Fatalf("%d alerts", n)
	}
}

func TestAlerts_LimitCountsOnlyNewOnes(t *testing.T) {
	w := newWorld(t, owner)
	w.addRoom(owner, "dm", "Owner", "join", false)
	w.cfg.AlertsPerHour = 2
	w.build()
	for i := range 2 {
		if code, _ := w.alert(fmt.Sprintf("key-limit-%d", i), alertBody, nil); code != 200 {
			t.Fatal(code)
		}
	}
	if code, _ := w.alert("key-limit-0", alertBody, nil); code != 200 {
		t.Errorf("a repeat counted: %d", code)
	}
	rec := w.do(call{method: http.MethodPost, path: "/api/v1/alerts", body: alertBody, header: http.Header{"Idempotency-Key": {"key-limit-9"}}})
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Errorf("third new alert: %d %v", rec.Code, rec.Header())
	}
	if n := w.count("SELECT count(*) FROM alerts"); n != 2 {
		t.Errorf("%d alerts, want 2 (nothing queued above the limit)", n)
	}
}

func TestAlerts_NoActorAndNoBadInput(t *testing.T) {
	w := newWorld(t, owner)
	w.addRoom(owner, "dm", "Owner", "join", false)
	for name, h := range map[string]http.Header{
		"actor token":      {"X-Actor-Token": {w.person()}},
		"actor started by": {"X-Actor-Started-By": {"none"}},
	} {
		if code, _ := w.alert("key-0000003", alertBody, h); code != http.StatusBadRequest {
			t.Errorf("%s: %d", name, code)
		}
	}
	for name, body := range map[string]string{
		"link of another host": `{"text":"x","link":"https://evil.example.com/approvals/42"}`,
		"prefix without slash": `{"text":"x","link":"https://agents.example.com.evil.com/a"}`,
		"link in the text":     `{"text":"see https://evil.example.com","link":"https://agents.example.com/a"}`,
		"dot segments":         `{"text":"x","link":"https://agents.example.com/a/../../b"}`,
		"encoded dot segments": `{"text":"x","link":"https://agents.example.com/a/%2e%2e/b"}`,
		"encoded slash":        `{"text":"x","link":"https://agents.example.com/a%2Fb"}`,
		"backslash":            `{"text":"x","link":"https://agents.example.com/a%5Cb"}`,
		"two lines":            `{"text":"a\nb","link":"https://agents.example.com/a"}`,
		"direction character":  `{"text":"a\u202eb","link":"https://agents.example.com/a"}`,
		"unknown field":        `{"text":"x","link":"https://agents.example.com/a","extra":1}`,
		"long text":            `{"text":"` + strings.Repeat("a", 201) + `","link":"https://agents.example.com/a"}`,
	} {
		if code, _ := w.alert("key-0000004", body, nil); code != http.StatusBadRequest {
			t.Errorf("%s: %d", name, code)
		}
	}
	if code, _ := w.alert("short", alertBody, nil); code != http.StatusBadRequest {
		t.Errorf("short key: %d", code)
	}
	if n := w.count("SELECT count(*) FROM alerts"); n != 0 {
		t.Fatalf("%d alerts from refused calls", n)
	}
}

func TestAlerts_OwnerRoom(t *testing.T) {
	w := newWorld(t, "")
	if code, _ := w.alert("key-0000005", alertBody, nil); code != http.StatusUnprocessableEntity {
		t.Errorf("unset: %d", code)
	}
	w2 := newWorld(t, owner)
	if code, _ := w2.alert("key-0000005", alertBody, nil); code != http.StatusUnprocessableEntity {
		t.Errorf("room the bot is not in: %d", code)
	}
	w2.addRoom(owner, "dm", "Owner", "join", false)
	w2.exec("UPDATE rooms SET encrypted = true WHERE room_id = $1", owner)
	if code, _ := w2.alert("key-0000005", alertBody, nil); code != http.StatusUnprocessableEntity {
		t.Errorf("encrypted room: %d", code)
	}
}

func TestAlerts_AgentsReadOnlyTheFixedWords(t *testing.T) {
	w := newWorld(t, owner)
	w.addRoom(owner, "dm", "Owner", "join", false)
	body := `{"text":"Approval of PRIVATE-TEXT waits.","link":"https://agents.example.com/approvals/42"}`
	if code, _ := w.alert("key-0000006", body, nil); code != 200 {
		t.Fatal(code)
	}
	w.exec("UPDATE outbound SET status = 'sent', event_id = '$alert'")
	page, err := history.Read(t.Context(), w.pool, mustSnap(t, w), config.Identity{UserID: bot}, owner, history.Query{})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, m := range page.Messages {
		if m.Text != nil && strings.Contains(*m.Text, "PRIVATE") {
			t.Fatalf("an agent reads the text of an alert: %q", *m.Text)
		}
		found = found || (m.Text != nil && *m.Text == store.AlertWords+"\nhttps://agents.example.com/approvals/42")
	}
	if !found {
		t.Fatalf("the alert is not in the history: %+v", page.Messages)
	}
}
