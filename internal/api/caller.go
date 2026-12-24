package api

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/jwtkeys"
)

type callerVerifier struct {
	v       *oidc.IDTokenVerifier
	allowed []string
}

// bearer puts the pod's own token on the read of the keys, as the API server asks.
type bearer struct {
	rt   http.RoundTripper
	file string
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	if b.file != "" {
		if tok, err := os.ReadFile(b.file); err == nil {
			r = r.Clone(r.Context())
			r.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tok)))
		}
	}
	return b.rt.RoundTrip(r)
}

func keyClient(rt http.RoundTripper, now func() time.Time) *http.Client {
	return &http.Client{Transport: &jwtkeys.Paced{RT: rt, Now: now, Every: keysEvery}, Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func newCallerVerifier(cfg config.API, now func() time.Time) (*callerVerifier, error) {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if cfg.JWKSCAFile != "" {
		if pem, err := os.ReadFile(cfg.JWKSCAFile); err == nil {
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(pem) {
				return nil, errors.New("api: API_JWKS_CA_FILE holds no certificate")
			}
			tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
		}
	}
	ctx := oidc.ClientContext(context.Background(), keyClient(bearer{rt: tr, file: cfg.JWKSTokenFile}, now))
	keys := &jwtkeys.Watched{Inner: oidc.NewRemoteKeySet(ctx, cfg.JWKSURL)}
	return &callerVerifier{allowed: cfg.Callers, v: oidc.NewVerifier(cfg.CallerIssuer, keys,
		&oidc.Config{ClientID: cfg.Audience, SupportedSigningAlgs: jwtkeys.Asymmetric})}, nil
}

// verify returns the token of the caller when it is a ServiceAccount token of the cluster for this
// service, not expired, with a subject that is listed.
func (c *callerVerifier) verify(r *http.Request) (string, error) {
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		return "", fail(http.StatusUnauthorized, "unauthenticated", "The caller is not proven.")
	}
	scheme, raw, ok := strings.Cut(values[0], " ")
	raw = strings.TrimSpace(raw)
	if !ok || !strings.EqualFold(scheme, "Bearer") || raw == "" {
		return "", fail(http.StatusUnauthorized, "unauthenticated", "The caller is not proven.")
	}
	ctx, failed := jwtkeys.Watch(r.Context())
	tok, err := c.v.Verify(ctx, raw)
	if failed.Set() {
		return "", fail(http.StatusServiceUnavailable, "cluster_unavailable", "The token cannot be checked right now.")
	}
	if err != nil || tok.Subject == "" {
		return "", fail(http.StatusUnauthorized, "unauthenticated", "The caller is not proven.")
	}
	if !slices.Contains(c.allowed, tok.Subject) {
		return "", fail(http.StatusForbidden, "caller_not_allowed", "This caller may not use the API.")
	}
	return raw, nil
}
