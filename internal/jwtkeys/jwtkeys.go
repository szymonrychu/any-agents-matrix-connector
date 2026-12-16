// Package jwtkeys holds what the readers of signing keys share: a pause between reads, and the
// fact that the keys could not be read, which go-oidc only reports as text.
package jwtkeys

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

// ErrThrottled is the error of a read that the pause refused.
var ErrThrottled = errors.New("jwtkeys: keys were read a moment ago")

// Paced lets the keys be read at most once in every Every. go-oidc reads them again for every
// token with an unknown key id or a bad signature, which anybody can send. A read that is
// refused while the keys are known is not a failure of the key server; while no read has worked
// yet it is.
type Paced struct {
	RT    http.RoundTripper
	Now   func() time.Time
	Every time.Duration
	mu    sync.Mutex
	last  time.Time
	works bool
}

// RoundTrip reads the keys, or refuses.
func (p *Paced) RoundTrip(r *http.Request) (*http.Response, error) {
	p.mu.Lock()
	if !p.last.IsZero() && p.Now().Sub(p.last) < p.Every {
		works := p.works
		p.mu.Unlock()
		if works {
			return nil, ErrThrottled
		}
		return nil, errors.New("jwtkeys: the keys could not be read a moment ago")
	}
	p.last = p.Now()
	p.mu.Unlock()
	resp, err := p.RT.RoundTrip(r)
	p.mu.Lock()
	p.works = err == nil && resp.StatusCode == http.StatusOK
	p.mu.Unlock()
	return resp, err
}

type failureKey struct{}

// Failure says that a check ended because the keys could not be read.
type Failure struct{ set bool }

// Set tells whether the keys could not be read.
func (f *Failure) Set() bool { return f.set }

// Watch returns a context for one check and the Failure it fills.
func Watch(ctx context.Context) (context.Context, *Failure) {
	f := &Failure{}
	return context.WithValue(ctx, failureKey{}, f), f
}

// Watched tells the check that the keys could not be read.
type Watched struct{ Inner oidc.KeySet }

// VerifySignature checks the signature with the inner set.
func (k *Watched) VerifySignature(ctx context.Context, jws string) ([]byte, error) {
	payload, err := k.Inner.VerifySignature(ctx, jws)
	if err != nil && !errors.Is(err, ErrThrottled) && strings.HasPrefix(err.Error(), "fetching keys") {
		if f, ok := ctx.Value(failureKey{}).(*Failure); ok {
			f.set = true
		}
	}
	return payload, err
}

// Asymmetric are the signing algorithms that are accepted; none, and the shared-secret ones, never.
var Asymmetric = []string{"RS256", "RS384", "RS512", "PS256", "PS384", "PS512", "ES256", "ES384", "ES512", "EdDSA"}
