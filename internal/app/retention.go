package app

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/errkind"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

// retainEvery is how often settled rows older than the retention are deleted.
const retainEvery = 24 * time.Hour

// pruneStatements delete the settled rows older than the cutoff ($1). Questions go with their
// runs and the files of a send with the send. Open rows, notes, rules and settings stay, and so
// do room requests and history crawls (as in the old connector).
var pruneStatements = []string{
	"DELETE FROM inbound WHERE received_at < $1 AND status IN ('handled', 'ignored', 'failed')",
	"DELETE FROM runs WHERE finished_at < $1 AND status IN ('done', 'failed')",
	"DELETE FROM outbound WHERE created_at < $1 AND status IN ('sent', 'failed')",
	"DELETE FROM sends WHERE created_at < $1 AND status IN ('sent', 'failed', 'refused')",
	"DELETE FROM bindings WHERE released_at < $1",
	"DELETE FROM attachment_fetches WHERE created_at < $1",
}

// prune deletes the settled rows older than cutoff in one transaction and returns how many.
func prune(ctx context.Context, db *pgxpool.Pool, cutoff time.Time) (int64, error) {
	var n int64
	err := store.InTx(ctx, db, func(tx pgx.Tx) error {
		for _, sql := range pruneStatements {
			tag, err := tx.Exec(ctx, sql, cutoff)
			if err != nil {
				return fmt.Errorf("retention: %w", err)
			}
			n += tag.RowsAffected()
		}
		return nil
	})
	return n, err
}

// pruneOld deletes what is older than the retention of the current settings.
func pruneOld(ctx context.Context, db *pgxpool.Pool, src settings.Source) (int64, error) {
	snap, err := src.Current(ctx)
	if err != nil {
		return 0, fmt.Errorf("retention: %w", err)
	}
	return prune(ctx, db, time.Now().AddDate(0, 0, -snap.Limits().History.RetentionDays))
}

// retain prunes at the start and then once a day until ctx ends. A failed pass is logged and
// tried again on the next day. The retention is read from the settings at each pass.
func retain(ctx context.Context, db *pgxpool.Pool, src settings.Source, log *slog.Logger) error {
	for {
		n, err := pruneOld(ctx, db, src)
		switch {
		case ctx.Err() != nil:
			return nil
		case err != nil:
			log.Warn("retention failed", slog.String("error_kind", errkind.Of(err)))
		case n > 0:
			log.Info("retention deleted old rows", slog.Int64("rows", n))
		}
		if sleep(ctx, retainEvery) != nil {
			return nil
		}
	}
}
