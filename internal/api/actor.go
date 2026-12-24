package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/google/uuid"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/jwtkeys"
)

const (
	maxActorToken = 8 << 10
	maxStartedBy  = 64
)

// actor is who really asks, proven by the token that came with the call.
type actor struct {
	person    bool
	subject   string // person: the subject of the login
	client    string // person: the azp
	session   uuid.UUID
	agent     string
	startedBy []uuid.UUID
}

// by is the form that objects, rules and requests record.
func (a *actor) by() string {
	if a.person {
		return "person:" + a.subject
	}
	return "session:" + a.session.String()
}

// sessions are the session itself and every session that led to it.
func (a *actor) sessions() []uuid.UUID { return append([]uuid.UUID{a.session}, a.startedBy...) }

type personVerifier struct {
	v      *oidc.IDTokenVerifier
	cfg    config.API
	issuer string
}

func newPersonVerifier(cfg config.API, now func() time.Time) *personVerifier {
	issuer := strings.TrimSuffix(cfg.OIDCIssuer, "/")
	ctx := oidc.ClientContext(context.Background(), keyClient(http.DefaultTransport, now))
	keys := &jwtkeys.Watched{Inner: oidc.NewRemoteKeySet(ctx, issuer+"/protocol/openid-connect/certs")}
	return &personVerifier{cfg: cfg, issuer: cfg.OIDCIssuer, v: oidc.NewVerifier(cfg.OIDCIssuer, keys,
		&oidc.Config{SkipClientIDCheck: true, SupportedSigningAlgs: jwtkeys.Asymmetric})}
}

func (p *personVerifier) verify(ctx context.Context, raw string) (*actor, bool) {
	ctx, failed := jwtkeys.Watch(ctx)
	tok, err := p.v.Verify(ctx, raw)
	if err != nil || failed.Set() || tok.Subject == "" {
		return nil, false
	}
	var c struct {
		Azp      string   `json:"azp"`
		Groups   []string `json:"groups"`
		Username string   `json:"preferred_username"`
		Host     string   `json:"clientHost"`
		Address  string   `json:"clientAddress"`
		ClientID string   `json:"clientId"`
	}
	if tok.Claims(&c) != nil || !slices.Contains(p.cfg.PersonClients, c.Azp) || !slices.Contains(c.Groups, p.cfg.OIDCGroup) {
		return nil, false
	}
	if strings.HasPrefix(c.Username, "service-account-") || c.Host != "" || c.Address != "" || c.ClientID != "" {
		return nil, false
	}
	return &actor{person: true, subject: tok.Subject, client: c.Azp}, true
}

func unproven() *apiError {
	return fail(http.StatusUnauthorized, "actor_unproven", "Who is asking could not be proven. Nothing was done.")
}

// peek reads the algorithm and the issuer of a token whose signature is not checked yet; they
// only decide which check is made, and the check itself never falls back to the other one.
func peek(token string) (alg, iss string, ok bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", "", false
	}
	var h struct {
		Alg string `json:"alg"`
	}
	var p struct {
		Iss string `json:"iss"`
	}
	for i, v := range []any{&h, &p} {
		b, err := base64.RawURLEncoding.DecodeString(parts[i])
		if err != nil || json.Unmarshal(b, v) != nil {
			return "", "", false
		}
	}
	return h.Alg, p.Iss, true
}

// proveActor proves the actor from X-Actor-Token alone. No other header, and nothing in the body,
// says who asks.
func (s *Server) proveActor(rq *req) (*actor, error) {
	tokens := rq.r.Header.Values("X-Actor-Token")
	if len(tokens) != 1 {
		return nil, unproven()
	}
	token := tokens[0]
	if token == "" || len(token) > maxActorToken || token == rq.token || strings.ContainsAny(token, " \t") {
		return nil, unproven()
	}
	alg, iss, ok := peek(token)
	if !ok || !slices.Contains(jwtkeys.Asymmetric, alg) || iss == s.d.Config.CallerIssuer {
		return nil, unproven()
	}
	if iss == s.d.Config.OIDCIssuer {
		a, ok := s.person.verify(rq.ctx, token)
		if !ok {
			return nil, unproven()
		}
		return a, nil
	}
	hr, err := http.NewRequestWithContext(rq.ctx, http.MethodPost, "http://api.invalid/", nil)
	if err != nil {
		return nil, unproven()
	}
	hr.Header.Set("Authorization", "Bearer "+token)
	c, err := s.session.Authenticate(hr)
	switch {
	case errors.Is(err, contract.ErrUnavailable):
		return nil, fail(http.StatusServiceUnavailable, "kagent_unavailable", "kagent could not be asked. Nothing was done.")
	case err != nil:
		return nil, unproven()
	}
	started, err := parseStartedBy(rq.r.Header.Values("X-Actor-Started-By"))
	if err != nil {
		return nil, err
	}
	return &actor{session: c.SessionID, agent: c.Agent.String(), startedBy: started}, nil
}

// parseStartedBy reads the sessions that led to this one: "none", or ids separated by commas.
// A malformed id refuses the whole call; it is never skipped.
func parseStartedBy(values []string) ([]uuid.UUID, error) {
	switch {
	case len(values) == 0:
		return nil, fail(http.StatusBadRequest, "origin_required", "A session must say which sessions started it, or none.")
	case len(values) > 1:
		return nil, fail(http.StatusBadRequest, "bad_request", "X-Actor-Started-By is given once.")
	case values[0] == "none":
		return nil, nil
	}
	items := strings.Split(values[0], ",")
	if len(items) > maxStartedBy {
		return nil, fail(http.StatusBadRequest, "bad_request", "X-Actor-Started-By has too many ids.")
	}
	ids := make([]uuid.UUID, 0, len(items))
	for _, item := range items {
		id, err := uuid.Parse(item)
		if err != nil || len(item) != 36 || id.String() != strings.ToLower(item) {
			return nil, fail(http.StatusBadRequest, "bad_request", "X-Actor-Started-By holds an id that is not a session id.")
		}
		ids = append(ids, id)
	}
	return ids, nil
}
