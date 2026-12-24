package jwtkeys_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/jwtkeys"
)

func TestPaced_ReadInsidePauseGetsTheKeptAnswer(t *testing.T) {
	var asked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		_, _ = w.Write([]byte(`{"keys":[]}`))
	}))
	defer srv.Close()
	now := time.Now()
	c := &http.Client{Transport: &jwtkeys.Paced{RT: http.DefaultTransport, Now: func() time.Time { return now }, Every: time.Minute}}
	read := func() string {
		resp, err := c.Get(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	if a, b := read(), read(); a != `{"keys":[]}` || a != b {
		t.Fatalf("reads gave %q and %q", a, b)
	}
	if asked.Load() != 1 {
		t.Fatalf("the key server was asked %d times, want 1", asked.Load())
	}
	now = now.Add(2 * time.Minute)
	read()
	if asked.Load() != 2 {
		t.Fatalf("after the pause: %d requests, want 2", asked.Load())
	}
}
