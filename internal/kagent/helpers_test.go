package kagent_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/kagent"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/kagent/fakekagent"
)

var agent = contract.AgentRef{Namespace: "agents", Name: "chat"}

func cfg(url string) config.Kagent {
	return config.Kagent{URL: url, OwnerIssuer: "https://sso.example.com/realms/test", OwnerSubject: "owner-1", SendTimeout: 90 * time.Second}
}

func newClient(t *testing.T, url string, opts ...kagent.Option) *kagent.Client {
	t.Helper()
	c, err := kagent.New(cfg(url), opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// fake returns a fake controller and a client of it that share a fake clock.
func fake(t *testing.T) (*fakekagent.Server, *kagent.Client, *fakekagent.Clock) {
	t.Helper()
	clk := fakekagent.NewClock(time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC))
	srv := fakekagent.New(t)
	srv.SetClock(clk)
	return srv, newClient(t, srv.URL, kagent.WithClock(clk)), clk
}

func newSession(t *testing.T, c *kagent.Client) uuid.UUID {
	t.Helper()
	id, err := c.CreateSession(t.Context(), agent, uuid.NewString(), "room")
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	waitForWithin(t, 5*time.Second, what, ok)
}

// waitForWithin is waitFor with its own limit, for a wait that real load can make slow.
func waitForWithin(t *testing.T, limit time.Duration, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func calls(srv *fakekagent.Server, method string) int {
	n := 0
	for _, c := range srv.Calls() {
		if c.Method == method {
			n++
		}
	}
	return n
}

func fixture(t *testing.T, name string, repl ...string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return []byte(strings.NewReplacer(repl...).Replace(string(b)))
}

// stub is a server that answers every A2A call with body and keeps what it was sent.
type stub struct {
	*httptest.Server
	mu     sync.Mutex
	params []json.RawMessage
}

func newStub(t *testing.T, status int, body []byte) *stub {
	t.Helper()
	s := &stub{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Params json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		s.mu.Lock()
		s.params = append(s.params, req.Params)
		s.mu.Unlock()
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *stub) lastParams(t *testing.T) map[string]json.RawMessage {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	var m map[string]json.RawMessage
	if len(s.params) == 0 || json.Unmarshal(s.params[len(s.params)-1], &m) != nil {
		t.Fatal("no params received")
	}
	return m
}

// sameJSON fails unless got and want are the same JSON value.
func sameJSON(t *testing.T, got, want []byte) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal(got, &g); err != nil {
		t.Fatalf("got %s: %v", got, err)
	}
	if err := json.Unmarshal(want, &w); err != nil {
		t.Fatal(err)
	}
	gb, _ := json.Marshal(g)
	wb, _ := json.Marshal(w)
	if string(gb) != string(wb) {
		t.Fatalf("JSON differs\n got: %s\nwant: %s", gb, wb)
	}
}
