package health_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/health"
)

func get(t *testing.T, h http.Handler, path string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec.Code, rec.Body.String()
}

func TestReadyz(t *testing.T) {
	tests := []struct {
		name     string
		ready    func(context.Context) error
		wantCode int
		wantBody string // never the reason
	}{
		{"ready", func(context.Context) error { return nil }, http.StatusOK, "ok\n"},
		{"not ready", func(context.Context) error { return errors.New("password=hunter2") }, http.StatusServiceUnavailable, "not ready\n"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := health.Handler(tc.ready)
			if got, body := get(t, h, "/readyz"); got != tc.wantCode || body != tc.wantBody {
				t.Errorf("/readyz = %d %q, want %d %q", got, body, tc.wantCode, tc.wantBody)
			}
			if got, _ := get(t, h, "/healthz"); got != http.StatusOK {
				t.Errorf("/healthz = %d, want 200 whatever ready says", got)
			}
		})
	}
}
