// Package fakeoperator is an in-memory session operator for tests: the three calls of its API
// that the connector makes, with the answers of operator v0.8.0.
package fakeoperator

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
)

var validID = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

type ref struct{ namespace, name string }

type session struct{ uid, pool, key string }

// Server is the fake; it is safe for concurrent use.
type Server struct {
	URL string

	mu         sync.Mutex
	tokens     map[ref]string
	sessions   map[ref]session
	messages   map[ref][]contract.PoolMessage
	failStatus int
	failLeft   int
	refused    []string
	duplicates int
}

// New starts a server that stops with the test.
func New(t testing.TB) *Server {
	s := &Server{tokens: map[ref]string{}, sessions: map[ref]session{}, messages: map[ref][]contract.PoolMessage{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/messages", s.post)
	mux.HandleFunc("GET /v1/sessions/{ns}/{name}", s.session)
	mux.HandleFunc("GET /v1/pools/{ns}/{pool}/queue", s.queue)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if status, ok := s.failure(); ok {
			fail(w, status)
			return
		}
		if token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); !ok || token == "" {
			fail(w, http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	s.URL = srv.URL
	return s
}

// AddPool adds the pool, or gives it a new token.
func (s *Server) AddPool(namespace, pool, token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokens[ref{namespace, pool}] = token
}

// RemovePool removes the pool; what it took stays known.
func (s *Server) RemovePool(namespace, pool string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.tokens, ref{namespace, pool})
}

// AddSession adds a living session of the pool.
func (s *Server) AddSession(namespace, name, uid, pool, key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions[ref{namespace, name}] = session{uid: uid, pool: pool, key: key}
}

// Fail answers the next n calls with status.
func (s *Server) Fail(status int, n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failStatus, s.failLeft = status, n
}

// RefuseText refuses with 422 every message whose text holds substr.
func (s *Server) RefuseText(substr string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refused = append(s.refused, substr)
}

// Messages are those the pool took, each id once, in order of arrival.
func (s *Server) Messages(namespace, pool string) []contract.PoolMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.messages[ref{namespace, pool}])
}

// Duplicates counts the messages whose id the pool had taken before.
func (s *Server) Duplicates() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.duplicates
}

func (s *Server) failure() (int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failLeft == 0 {
		return 0, false
	}
	s.failLeft--
	return s.failStatus, true
}

// opens must be called with the lock held.
func (s *Server) opens(r *http.Request, namespace, pool string) bool {
	token, ok := s.tokens[ref{namespace, pool}]
	return ok && r.Header.Get("Authorization") == "Bearer "+token
}

func (s *Server) post(w http.ResponseWriter, r *http.Request) {
	var m contract.PoolMessage
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if d.Decode(&m) != nil || !validID.MatchString(m.ID) || strings.HasPrefix(m.ID, "aaso:") || m.Text == "" {
		fail(w, http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.opens(r, m.Namespace, m.Pool) {
		fail(w, http.StatusNotFound)
		return
	}
	for _, substr := range s.refused {
		if strings.Contains(m.Text, substr) || strings.Contains(m.FollowupText, substr) {
			fail(w, http.StatusUnprocessableEntity)
			return
		}
	}
	pool := ref{m.Namespace, m.Pool}
	duplicate := slices.ContainsFunc(s.messages[pool], func(old contract.PoolMessage) bool { return old.ID == m.ID })
	if duplicate {
		s.duplicates++
	} else {
		s.messages[pool] = append(s.messages[pool], m)
	}
	reply(w, http.StatusAccepted, map[string]any{"id": m.ID, "duplicate": duplicate, "state": "queued"})
}

func (s *Server) session(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	namespace, name := r.PathValue("ns"), r.PathValue("name")
	found, ok := s.sessions[ref{namespace, name}]
	if !ok || !s.opens(r, namespace, found.pool) {
		fail(w, http.StatusNotFound)
		return
	}
	reply(w, http.StatusOK, map[string]any{"namespace": namespace, "name": name, "uid": found.uid, "pool": found.pool, "key": found.key})
}

func (s *Server) queue(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.opens(r, r.PathValue("ns"), r.PathValue("pool")) {
		fail(w, http.StatusNotFound)
		return
	}
	reply(w, http.StatusOK, map[string]any{"waiting": []any{}, "running": []any{}})
}

var codes = map[int]string{
	http.StatusBadRequest:            "bad_request",
	http.StatusUnauthorized:          "unauthorized",
	http.StatusNotFound:              "not_found",
	http.StatusRequestEntityTooLarge: "too_large",
	http.StatusUnprocessableEntity:   "blocked_command",
	http.StatusServiceUnavailable:    "too_many_requests",
	http.StatusGatewayTimeout:        "timeout",
}

func fail(w http.ResponseWriter, status int) {
	code, ok := codes[status]
	if !ok {
		code = "internal"
	}
	reply(w, status, map[string]string{"error": code})
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
