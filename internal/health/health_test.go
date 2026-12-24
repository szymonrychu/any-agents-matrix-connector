package health_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/health"
)

func get(t *testing.T, h http.Handler, path string) int {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec.Code
}

func TestReadyz(t *testing.T) {
	tests := []struct {
		name     string
		ready    func(context.Context) error
		wantCode int
	}{
		{"ready", func(context.Context) error { return nil }, http.StatusOK},
		{"not ready", func(context.Context) error { return errors.New("database down") }, http.StatusServiceUnavailable},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := health.Handler(tc.ready)
			if got := get(t, h, "/readyz"); got != tc.wantCode {
				t.Errorf("/readyz = %d, want %d", got, tc.wantCode)
			}
			if got := get(t, h, "/healthz"); got != http.StatusOK {
				t.Errorf("/healthz = %d, want 200 whatever ready says", got)
			}
		})
	}
}

func TestReadyzDoesNotLeakTheReason(t *testing.T) {
	h := health.Handler(func(context.Context) error { return errors.New("password=hunter2") })
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if body := rec.Body.String(); body != "not ready\n" {
		t.Errorf("body = %q, want the fixed text", body)
	}
}

func TestUnknownPathIs404(t *testing.T) {
	h := health.Handler(func(context.Context) error { return nil })
	if got := get(t, h, "/other"); got != http.StatusNotFound {
		t.Errorf("/other = %d, want 404", got)
	}
}
