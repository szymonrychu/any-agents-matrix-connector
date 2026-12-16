// Package jwtkeys holds what the readers of signing keys share: a pause between reads, and the
// fact that the keys could not be read, which go-oidc only reports as text.
package jwtkeys

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

// maxKeys bounds the answer of a key server that is kept.
const maxKeys = 1 << 20

// Paced lets the key server be asked at most once in every Every. go-oidc reads the keys again for
// every token with an unknown key id or a bad signature, which anybody can send, and again when
// two checks meet an empty cache. A read inside the pause gets the kept answer of the last good
// read; when the last read failed it is an error as well.
type Paced struct {
	RT    http.RoundTripper
	Now   func() time.Time
	Every time.Duration
	mu    sync.Mutex
	last  time.Time
	body  []byte // the last good answer, nil when the last read failed
	head  http.Header
}

// RoundTrip reads the keys, or gives the kept answer.
func (p *Paced) RoundTrip(r *http.Request) (*http.Response, error) {
	p.mu.Lock()
	if !p.last.IsZero() && p.Now().Sub(p.last) < p.Every {
		body, head := p.body, p.head
		p.mu.Unlock()
		if body == nil {
			return nil, errors.New("jwtkeys: the keys could not be read a moment ago")
		}
		return answer(r, body, head), nil
	}
	p.last = p.Now()
	p.body = nil
	p.mu.Unlock()
	resp, err := p.RT.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxKeys+1))
	if err != nil || len(body) > maxKeys {
		return nil, errors.New("jwtkeys: the answer of the key server could not be read")
	}
	if resp.StatusCode == http.StatusOK {
		p.mu.Lock()
		p.body, p.head = body, resp.Header.Clone()
		p.mu.Unlock()
	}
	out := answer(r, body, resp.Header)
	out.Status, out.StatusCode = resp.Status, resp.StatusCode
	return out, nil
}

func answer(r *http.Request, body []byte, head http.Header) *http.Response {
	return &http.Response{Status: "200 OK", StatusCode: http.StatusOK, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: head.Clone(), Body: io.NopCloser(bytes.NewReader(body)), ContentLength: int64(len(body)), Request: r}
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
	if err != nil && strings.HasPrefix(err.Error(), "fetching keys") {
		if f, ok := ctx.Value(failureKey{}).(*Failure); ok {
			f.set = true
		}
	}
	return payload, err
}

// Asymmetric are the signing algorithms that are accepted; none, and the shared-secret ones, never.
var Asymmetric = []string{"RS256", "RS384", "RS512", "PS256", "PS384", "PS512", "ES256", "ES384", "ES512", "EdDSA"}
