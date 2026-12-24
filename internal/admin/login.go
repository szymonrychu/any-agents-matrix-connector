// Package admin is the owner's page: plain HTML, no JavaScript. It decides who may talk to which
// agent and approves new chats, so nothing is shown or changed before the login is checked, and
// text from strangers only ever reaches the browser through html/template.
package admin

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/jwtkeys"
)

// The refusals of Verify. ErrUnauthorized is a 401: no token or one that does not entitle. ErrKeysUnavailable is a 503: the
// token could not be checked because the keys of the login server could not be read; it never lets anybody in.
var (
	ErrUnauthorized    = errors.New("admin: not signed in")
	ErrKeysUnavailable = errors.New("admin: the keys of the login server are not available")
)

const (
	keysTimeout = 5 * time.Second
	// keysEvery is the shortest time between two reads of the keys. go-oidc reads them again for
	// every token with an unknown key id or a bad signature, which anybody can send.
	keysEvery = 30 * time.Second
)

// Verifier checks the access token that the gateway forwards: RS256 signature against the keys of
// the issuer, iss, exp, then azp and groups by hand. It reads nothing else of the request.
type Verifier struct {
	cfg config.Page
	v   *oidc.IDTokenVerifier
}

// NewVerifier returns a Verifier for the issuer of cfg. The keys are read when the first token
// arrives and again when a token names a key that is not known; the keys that were read stay in use
// while the login server is away.
func NewVerifier(cfg config.Page) *Verifier { return newVerifier(cfg, time.Now) }

func newVerifier(cfg config.Page, now func() time.Time) *Verifier {
	issuer := strings.TrimSuffix(cfg.OIDCIssuer, "/")
	paced := &jwtkeys.Paced{RT: http.DefaultTransport, Now: now, Every: keysEvery}
	client := oidc.ClientContext(context.Background(), &http.Client{Transport: paced, Timeout: keysTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }})
	keys := &jwtkeys.Watched{Inner: oidc.NewRemoteKeySet(client, issuer+"/protocol/openid-connect/certs")}
	return &Verifier{cfg: cfg, v: oidc.NewVerifier(cfg.OIDCIssuer, keys, &oidc.Config{
		SkipClientIDCheck:    true,
		SupportedSigningAlgs: []string{oidc.RS256},
	})}
}

// Verify returns the subject of the request's access token, or ErrUnauthorized or
// ErrKeysUnavailable. X-Forwarded-User and similar headers are not read.
func (v *Verifier) Verify(r *http.Request) (subject string, err error) {
	scheme, raw, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || strings.TrimSpace(raw) == "" {
		return "", ErrUnauthorized
	}
	ctx, failed := jwtkeys.Watch(r.Context())
	token, err := v.v.Verify(ctx, strings.TrimSpace(raw))
	if failed.Set() {
		return "", ErrKeysUnavailable
	}
	if err != nil {
		return "", ErrUnauthorized
	}
	var claims struct {
		Azp    string   `json:"azp"`
		Groups []string `json:"groups"`
	}
	if err := token.Claims(&claims); err != nil || claims.Azp != v.cfg.OIDCClient || !slices.Contains(claims.Groups, v.cfg.OIDCGroup) || token.Subject == "" {
		return "", ErrUnauthorized
	}
	return token.Subject, nil
}
