// Package api is the JSON API for kagent-console: chats and requests that wait, and the four
// decisions on them. Every request proves its caller (a ServiceAccount token) and, but for alerts,
// its actor (a person or a kagent session) before anything else is read or changed.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/errkind"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/kagent"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/roomactions"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
)

const (
	prefix         = "/api/v1"
	maxBody        = 16 << 10
	handlerTimeout = 20 * time.Second
	keysEvery      = 30 * time.Second
)

// Deps is what the API works with.
type Deps struct {
	Pool     *pgxpool.Pool
	Settings settings.Store
	Kagent   contract.Kagent
	Config   config.API
	Page     config.Page
}

// Server is the API.
type Server struct {
	d       Deps
	log     *slog.Logger
	caller  *callerVerifier
	person  *personVerifier
	session contract.Authenticator
	actions roomactions.Env
	pageURL string
}

type reqKey struct{}

// req is one request after the caller is proven.
type req struct {
	w     http.ResponseWriter
	r     *http.Request
	ctx   context.Context
	actor *actor
	s     *Server
	token string // the token of the caller
}

// New returns the API handler, to be served under /api/v1.
func New(d Deps) (http.Handler, error) {
	if len(d.Config.Callers) == 0 {
		return nil, errors.New("api: no caller is set")
	}
	s := &Server{d: d, log: slog.Default().With("part", "api"), session: kagent.NewAuthenticator(d.Kagent, d.Config.Audience),
		actions: roomactions.Env{Pool: d.Pool, Settings: d.Settings, Identity: d.Page.Identity}, pageURL: d.Page.PublicURL}
	var err error
	if s.caller, err = newCallerVerifier(d.Config, time.Now); err != nil {
		return nil, err
	}
	s.person = newPersonVerifier(d.Config, time.Now)
	mux := http.NewServeMux()
	route := func(pattern string, needActor bool, h func(*req) error) {
		mux.HandleFunc(pattern, s.wrap(needActor, h))
	}
	route("GET "+prefix+"/chats", true, s.listChats)
	route("GET "+prefix+"/chats/{id}", true, s.getChat)
	route("GET "+prefix+"/requests", true, s.listRequests)
	route("GET "+prefix+"/requests/{id}", true, s.getRequest)
	route("POST "+prefix+"/chats/{id}/allow", true, s.allow)
	route("POST "+prefix+"/chats/{id}/block", true, s.block)
	route("POST "+prefix+"/requests/{id}/approve", true, s.decide(true))
	route("POST "+prefix+"/requests/{id}/reject", true, s.decide(false))
	route("POST "+prefix+"/alerts", false, s.alert)
	mux.HandleFunc("/", s.wrap(false, func(*req) error { return fail(http.StatusNotFound, "bad_request", "There is nothing here.") }))
	return s.guard(mux), nil
}

// guard sets the headers of every answer, limits time and size, and proves the caller.
func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Content-Type", "application/json")
		defer func() {
			if p := recover(); p != nil {
				if p == http.ErrAbortHandler {
					panic(p)
				}
				s.log.Error("api panic", "kind", fmt.Sprintf("%T", p))
				writeError(w, fail(http.StatusInternalServerError, "bad_request", "Something went wrong. Nothing was done."))
			}
		}()
		ctx, cancel := context.WithTimeout(r.Context(), handlerTimeout)
		defer cancel()
		r = r.WithContext(ctx)
		r.Body = http.MaxBytesReader(w, r.Body, maxBody)
		token, err := s.caller.verify(r)
		if err != nil {
			s.refused(r, err)
			writeError(w, err)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(ctx, reqKey{}, token)))
	})
}

// wrap runs a handler after the actor is proven, when it needs one.
func (s *Server) wrap(needActor bool, h func(*req) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rq := &req{w: w, r: r, ctx: r.Context(), s: s}
		rq.token, _ = r.Context().Value(reqKey{}).(string)
		if needActor {
			a, err := s.proveActor(rq)
			if err != nil {
				s.refused(r, err)
				writeError(w, err)
				return
			}
			rq.actor = a
			rq.ctx = settings.WithActor(rq.ctx, settings.Actor{By: a.by(), From: "api"})
		}
		if err := h(rq); err != nil {
			s.refused(r, err)
			writeError(w, err)
		}
	}
}

func (s *Server) refused(r *http.Request, err error) {
	var e *apiError
	if errors.As(err, &e) && e.status < 500 {
		s.log.Info("api refused", "route", r.Pattern, "status", e.status, "code", e.Code)
		return
	}
	s.log.Warn("api failed", "route", r.Pattern, "error_kind", errkind.Of(err))
}

// readJSON reads a body that holds one object and no field that is not named in v. An empty
// body is accepted when optional.
func readJSON(r *http.Request, v any, optional bool) error {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return fail(http.StatusBadRequest, "bad_request", "The body could not be read.")
	}
	if len(body) == 0 && optional {
		return nil
	}
	dec := json.NewDecoder(bytesReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil || dec.More() {
		return fail(http.StatusBadRequest, "bad_request", "The body is not the JSON object this call takes.")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
