package files

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/errkind"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

func (f *Files) get(w http.ResponseWriter, r *http.Request) {
	c, ok := contract.CallerFrom(r.Context())
	if !ok {
		reply(w, http.StatusUnauthorized, map[string]string{"error": "unauthenticated"})
		return
	}
	d, err := store.ClaimDownload(r.Context(), f.p, hashToken(r.PathValue("token")), c.SessionID, f.now())
	if err != nil {
		f.log.Error("download lookup failed", slog.String("error_kind", errkind.Of(err)))
		reply(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
		return
	}
	if d == nil {
		notFound(w)
		return
	}
	// The file is deleted only after the whole body went out; a cut transfer opens the address again.
	delivered := false
	defer func() {
		ctx := context.WithoutCancel(r.Context())
		var err error
		if delivered {
			err = store.DeleteDownload(ctx, f.p, d.ID)
		} else {
			err = store.ReopenDownload(ctx, f.p, d.ID)
		}
		if err != nil {
			f.log.Error("download state not saved", slog.String("download", d.ID.String()), slog.Bool("delivered", delivered), slog.String("error_kind", errkind.Of(err)))
		}
	}()
	release, err := acquire(r.Context())
	if err != nil {
		w.Header().Set("Retry-After", retryAfter)
		reply(w, http.StatusServiceUnavailable, map[string]string{"error": "busy"})
		return
	}
	defer release.Release()
	f.setDeadline(http.NewResponseController(w).SetWriteDeadline)
	data, err := store.DownloadBytes(r.Context(), f.p, d.ID)
	if err != nil {
		f.log.Error("download bytes not read", slog.String("error_kind", errkind.Of(err)))
		reply(w, http.StatusInternalServerError, map[string]string{"error": "internal"})
		return
	}
	h := w.Header()
	h.Set("Content-Type", d.Mime)
	h.Set("Content-Length", strconv.Itoa(len(data)))
	h.Set("Content-Disposition", `attachment; filename="`+d.Name+`"`) // Name is made of [A-Za-z0-9._-]
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(data); err != nil {
		f.log.Info("download cut", slog.String("session", c.SessionID.String()), slog.String("download", d.ID.String()))
		return
	}
	if err := http.NewResponseController(w).Flush(); err != nil || r.Context().Err() != nil {
		f.log.Info("download cut", slog.String("session", c.SessionID.String()), slog.String("download", d.ID.String()))
		return
	}
	delivered = true
	f.log.Info("download served", slog.String("session", c.SessionID.String()), slog.String("download", d.ID.String()), slog.Int("bytes", len(data)))
}

// Sweep deletes the uploads and downloads that expired, with their bytes, and returns how many.
func (f *Files) Sweep(ctx context.Context) (int64, error) {
	now := f.now()
	up, err := store.DeleteExpiredUploads(ctx, f.p, now)
	if err != nil {
		return 0, err
	}
	down, err := store.DeleteExpiredDownloads(ctx, f.p, now)
	if err != nil {
		return 0, err
	}
	_, err = store.DeleteAttachmentFetchesBefore(ctx, f.p, now.Add(-fetchWindow))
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
				f.log.Error("sweep of expired files failed", slog.String("error_kind", errkind.Of(err)))
			} else if n > 0 {
				f.log.Info("expired files deleted", slog.Int64("count", n))
			}
		}
	}
}
