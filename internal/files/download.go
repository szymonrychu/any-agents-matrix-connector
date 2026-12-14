package files

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/szymonrychu/kagent-matrix-connector/internal/contract"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
)

func (f *Files) get(w http.ResponseWriter, r *http.Request) {
	c, ok := contract.CallerFrom(r.Context())
	if !ok {
		reply(w, http.StatusUnauthorized, map[string]string{"error": "unauthenticated"})
		return
	}
	d, err := store.TakeDownload(r.Context(), f.p, hashToken(r.PathValue("token")), c.SessionID, f.now())
	if err != nil {
		f.log.Error("download lookup failed", slog.Any("error", err))
		reply(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
		return
	}
	if d == nil {
		notFound(w)
		return
	}
	h := w.Header()
	h.Set("Content-Type", d.Mime)
	h.Set("Content-Length", strconv.Itoa(len(d.Data)))
	h.Set("Content-Disposition", `attachment; filename="`+d.Name+`"`) // Name is made of [A-Za-z0-9._-]
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(d.Data)
	f.log.Info("download served", slog.String("session", c.SessionID.String()), slog.String("download", d.ID.String()), slog.Int("bytes", len(d.Data)))
}

// Sweep deletes the uploads and downloads that expired, with their bytes, and returns how many.
func (f *Files) Sweep(ctx context.Context) (int64, error) {
	now := f.now()
	up, err := store.DeleteExpiredUploads(ctx, f.p, now)
	if err != nil {
		return 0, err
	}
	down, err := store.DeleteExpiredDownloads(ctx, f.p, now)
	return up + down, err
}

// Run sweeps every minute until ctx ends.
func (f *Files) Run(ctx context.Context) error {
	t := time.NewTicker(sweepEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			if n, err := f.Sweep(ctx); err != nil && ctx.Err() == nil {
				f.log.Error("sweep of expired files failed", slog.Any("error", err))
			} else if n > 0 {
				f.log.Info("expired files deleted", slog.Int64("count", n))
			}
		}
	}
}
