// Package fakebridge is a test double of the bridge's provisioning API (/v3/whoami,
// /v3/search_users, /v3/create_dm/{id}). It records every request and checks the bearer token.
package fakebridge

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// Request is one call the fake received.
type Request struct {
	Method, Path, RawPath, UserID, Authorization, Body string
}

// Failure makes the fake answer every call with an error.
type Failure struct {
	Status        int
	Code, Message string
}

// Bridge is the fake. Set its fields before the calls; they are not locked.
type Bridge struct {
	URL string // the provisioning address: the client adds /v3/...

	Whoami map[string]any
	// Search maps a query to the users it finds, each a JSON object with id, name, mxid, dm_room_mxid.
	Search map[string][]map[string]any
	// DMs maps a Facebook id to the answer of create_dm; an id without an entry is M_NOT_FOUND.
	DMs      map[string]map[string]any
	DMStatus int // the status of a good create_dm answer, 201 by default
	Down     bool
	Fail     *Failure
	// RedirectTo answers every call with a 307 to this address.
	RedirectTo string

	userID, token string
	mu            sync.Mutex
	requests      []Request
}

// New starts the fake for the bot and the secret it accepts. It stops when the test ends.
func New(t testing.TB, userID, token string) *Bridge {
	b := &Bridge{
		Whoami: map[string]any{}, Search: map[string][]map[string]any{}, DMs: map[string]map[string]any{},
		DMStatus: http.StatusCreated, userID: userID, token: token,
	}
	srv := httptest.NewServer(http.HandlerFunc(b.serve))
	t.Cleanup(srv.Close)
	b.URL = srv.URL
	return b
}

// Requests returns every call so far.
func (b *Bridge) Requests() []Request {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]Request(nil), b.requests...)
}

// Calls returns "METHOD path" of every call so far.
func (b *Bridge) Calls() []string {
	var out []string
	for _, r := range b.Requests() {
		out = append(out, r.Method+" "+r.Path)
	}
	return out
}

func (b *Bridge) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	b.mu.Lock()
	b.requests = append(b.requests, Request{r.Method, r.URL.Path, r.URL.EscapedPath(), r.URL.Query().Get("user_id"), r.Header.Get("Authorization"), string(body)})
	b.mu.Unlock()
	switch {
	case b.RedirectTo != "":
		http.Redirect(w, r, b.RedirectTo, http.StatusTemporaryRedirect)
	case b.Down:
		answer(w, http.StatusBadGateway, map[string]any{"errcode": "M_UNKNOWN", "error": "down"})
	case r.Header.Get("Authorization") != "Bearer "+b.token:
		answer(w, http.StatusUnauthorized, map[string]any{"errcode": "M_UNKNOWN_TOKEN", "error": "unknown token"})
	case b.Fail != nil:
		answer(w, b.Fail.Status, map[string]any{"errcode": b.Fail.Code, "error": b.Fail.Message})
	case r.URL.Path == "/v3/whoami":
		answer(w, http.StatusOK, b.Whoami)
	case r.URL.Path == "/v3/search_users":
		var q struct{ Query string }
		_ = json.Unmarshal(body, &q)
		answer(w, http.StatusOK, map[string]any{"results": b.Search[q.Query]})
	case strings.HasPrefix(r.URL.Path, "/v3/create_dm/"):
		dm, ok := b.DMs[strings.TrimPrefix(r.URL.Path, "/v3/create_dm/")]
		if !ok {
			answer(w, http.StatusNotFound, map[string]any{"errcode": "M_NOT_FOUND", "error": "unknown"})
			return
		}
		answer(w, b.DMStatus, dm)
	default:
		answer(w, http.StatusNotFound, map[string]any{"errcode": "M_UNRECOGNIZED", "error": "no route"})
	}
}

func answer(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
