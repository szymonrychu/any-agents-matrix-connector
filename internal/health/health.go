// Package health serves the liveness and readiness endpoints.
package health

import (
	"context"
	"net/http"
)

// Handler serves /healthz (always 200 while the process runs) and /readyz (200
// when ready returns nil, otherwise 503). The reason of a failed check is never
// sent to the caller. A nil ready means always ready.
func Handler(ready func(context.Context) error) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if ready != nil {
			if err := ready(r.Context()); err != nil {
				http.Error(w, "not ready", http.StatusServiceUnavailable)
				return
			}
		}
		_, _ = w.Write([]byte("ok\n"))
	})
	return mux
}
