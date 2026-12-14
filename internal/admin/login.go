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
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"

	"github.com/szymonrychu/kagent-matrix-connector/internal/config"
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

var errKeysThrottled = errors.New("admin: keys were read a moment ago")

// pacedKeys lets the keys be read at most once in every keysEvery. A read that is refused while
// the keys are known is not a failure of the login server; while no read has worked yet it is.
type pacedKeys struct {
	rt    http.RoundTripper
	now   func() time.Time
	mu    sync.Mutex
	last  time.Time
	works bool
}

func (p *pacedKeys) RoundTrip(r *http.Request) (*http.Response, error) {
	p.mu.Lock()
	if !p.last.IsZero() && p.now().Sub(p.last) < keysEvery {
		works := p.works
		p.mu.Unlock()
		if works {
			return nil, errKeysThrottled
		}
		return nil, errors.New("admin: the keys could not be read a moment ago")
	}
	p.last = p.now()
	p.mu.Unlock()
	resp, err := p.rt.RoundTrip(r)
	p.mu.Lock()
	p.works = err == nil && resp.StatusCode == http.StatusOK
	p.mu.Unlock()
	return resp, err
}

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
	paced := &pacedKeys{rt: http.DefaultTransport, now: now}
	client := oidc.ClientContext(context.Background(), &http.Client{Transport: paced, Timeout: keysTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }})
	keys := &watchedKeys{inner: oidc.NewRemoteKeySet(client, issuer+"/protocol/openid-connect/certs")}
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
	var failed keysFailure
	token, err := v.v.Verify(context.WithValue(r.Context(), keysFailureKey{}, &failed), strings.TrimSpace(raw))
	if failed.set {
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

type keysFailureKey struct{}

type keysFailure struct{ set bool }

// watchedKeys tells Verify that the keys could not be read, which go-oidc only reports as text
// that the verifier wraps again.
type watchedKeys struct{ inner oidc.KeySet }

func (k *watchedKeys) VerifySignature(ctx context.Context, jws string) ([]byte, error) {
	payload, err := k.inner.VerifySignature(ctx, jws)
	if err != nil && !errors.Is(err, errKeysThrottled) && strings.HasPrefix(err.Error(), "fetching keys") {
		if f, ok := ctx.Value(keysFailureKey{}).(*keysFailure); ok {
			f.set = true
		}
	}
	return payload, err
}
