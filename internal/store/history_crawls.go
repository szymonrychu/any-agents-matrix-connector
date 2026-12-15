package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// The reason of a crawl that ended on an unexpected error.
const CrawlInternalError = "internal_error"

const crawlColumns = "id, room_id, status, reason, token, events, inserted, not_before, created_at, updated_at, done_at"

func scanCrawl(row pgx.Row) (HistoryCrawl, error) {
	var c HistoryCrawl
	err := row.Scan(&c.ID, &c.RoomID, &c.Status, &c.Reason, &c.Token, &c.Events, &c.Inserted, &c.NotBefore, &c.CreatedAt, &c.UpdatedAt, &c.DoneAt)
	return c, err
}

// EnqueueBoundCrawls queues one crawl for every room with an active binding that never had one,
// and returns how many it queued.
func EnqueueBoundCrawls(ctx context.Context, db DB) (int64, error) {
	tag, err := db.Exec(ctx, `
		INSERT INTO history_crawls (room_id, status)
		SELECT DISTINCT room_id, 'queued' FROM bindings WHERE released_at IS NULL
		ON CONFLICT (room_id) DO NOTHING`)
	return tag.RowsAffected(), err
}

// NextReadyCrawl returns the oldest queued or crawling crawl that may run at now; nil without one.
func NextReadyCrawl(ctx context.Context, db DB, now time.Time) (*HistoryCrawl, error) {
	c, err := scanCrawl(db.QueryRow(ctx, `
		SELECT `+crawlColumns+` FROM history_crawls
		WHERE status IN ('queued', 'crawling') AND (not_before IS NULL OR not_before <= $1) ORDER BY id LIMIT 1`, now))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

func crawlMove(ctx context.Context, db DB, set string, id int64, from string, args ...any) (bool, error) {
	args = append([]any{id, from}, args...)
	tag, err := db.Exec(ctx, "UPDATE history_crawls SET "+set+", updated_at = now() WHERE id = $1 AND status = $2", args...)
	return tag.RowsAffected() == 1, err
}

// StartCrawl moves a queued crawl to crawling from a token (empty: the edge of the timeline).
func StartCrawl(ctx context.Context, db DB, id int64, token string) (bool, error) {
	return crawlMove(ctx, db, "status = 'crawling', token = $3, not_before = NULL", id, "queued", nilIfEmpty(token))
}

// CrawlProgress records a page of a crawling crawl: the next token and the totals.
func CrawlProgress(ctx context.Context, db DB, id int64, token string, events, inserted int) (bool, error) {
	return crawlMove(ctx, db, "token = $3, events = $4, inserted = $5, not_before = NULL", id, "crawling", nilIfEmpty(token), events, inserted)
}

// DeferCrawl postpones a queued or crawling crawl, which stays in its status, until notBefore.
func DeferCrawl(ctx context.Context, db DB, id int64, status string, notBefore time.Time) (bool, error) {
	if status != "queued" && status != "crawling" {
		return false, fmt.Errorf("history crawl: only a queued or crawling crawl is deferred, not %q", status)
	}
	return crawlMove(ctx, db, "not_before = $3", id, status, notBefore)
}

// FinishCrawl ends a crawling or queued crawl as done or failed.
func FinishCrawl(ctx context.Context, db DB, id int64, status, reason string) (bool, error) {
	if status != "done" && status != "failed" {
		return false, fmt.Errorf("history crawl: a crawl ends as done or failed, not %q", status)
	}
	for _, from := range []string{"crawling", "queued"} {
		ok, err := crawlMove(ctx, db, "status = $3, reason = $4, done_at = now()", id, from, status, reason)
		if err != nil || ok {
			return ok, err
		}
	}
	return false, nil
}
