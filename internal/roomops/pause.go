package roomops

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/szymonrychu/kagent-matrix-connector/internal/policy"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
)

// PauseResult holds the messages that the pause took from the queue, and when it began.
type PauseResult struct {
	Ignored []int64
	At      time.Time
}

// Pause stops the answers in the room: it sets the pause and makes the waiting messages
// ignored as paused, keeping their text. An open run goes on to its end.
func Pause(ctx context.Context, p *pgxpool.Pool, roomID string) (PauseResult, error) {
	var res PauseResult
	err := store.InTx(ctx, p, func(tx pgx.Tx) error {
		if _, err := roomOf(ctx, tx, roomID); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, "SELECT now()").Scan(&res.At); err != nil {
			return fmt.Errorf("pause: %w", err)
		}
		if _, err := store.SetRoomSettings(ctx, tx, roomID, store.RoomSettingsPatch{Paused: store.Put(true)}); err != nil {
			return fmt.Errorf("pause: %w", err)
		}
		rows, err := tx.Query(ctx, "UPDATE inbound SET status = 'ignored', reason = $2 WHERE room_id = $1 AND status = 'new' RETURNING id",
			roomID, policy.ReasonPaused)
		if err != nil {
			return fmt.Errorf("pause: %w", err)
		}
		res.Ignored, err = pgx.CollectRows(rows, pgx.RowTo[int64])
		return err
	})
	return res, err
}

// Unanswered returns the messages of the room that the pause left without an answer: those it
// took from the queue and those that came since, oldest first.
func Unanswered(ctx context.Context, db store.DB, roomID string, res PauseResult) ([]store.Inbound, error) {
	rows, err := db.Query(ctx, `SELECT * FROM inbound WHERE room_id = $1 AND status = 'ignored' AND reason = $2
		AND (id = ANY($3) OR received_at >= $4) ORDER BY COALESCE(origin_ts, received_at), id`,
		roomID, policy.ReasonPaused, res.Ignored, res.At)
	if err != nil {
		return nil, fmt.Errorf("unanswered: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowToStructByName[store.Inbound])
}

// StillOpenError is the error of WaitIdle when a run of the room is still open at the end of
// the wait.
type StillOpenError struct {
	Run store.Run
}

func (e *StillOpenError) Error() string {
	return fmt.Sprintf("run %d (%s since %s) is still open", e.Run.ID, e.Run.Status, e.Run.StartedAt.UTC().Format(time.RFC3339))
}

// PendingPostsError is the error of WaitIdle when no run is open but posts of the room still wait
// in the outbox (R40: a pending row of a paused room is still posted), or sends of the agent are
// still queued, at the end of the wait.
type PendingPostsError struct {
	IDs     []int64 // outbound rows, not counting notices
	SendIDs []int64 // sends still queued or being sent
}

func (e *PendingPostsError) Error() string {
	return fmt.Sprintf("agent posts are still pending: outbound rows %v, sends %v", e.IDs, e.SendIDs)
}

// pendingPosts returns the unsent agent posts of the room: outbound rows that are pending (a
// notice is a fixed line of the connector, not an agent post) and sends not yet turned into rows.
func pendingPosts(ctx context.Context, db store.DB, roomID string) (out, sends []int64, err error) {
	rows, err := db.Query(ctx, "SELECT id FROM outbound WHERE room_id = $1 AND status = 'pending' AND kind <> 'notice' ORDER BY id", roomID)
	if err != nil {
		return nil, nil, fmt.Errorf("wait: %w", err)
	}
	if out, err = pgx.CollectRows(rows, pgx.RowTo[int64]); err != nil {
		return nil, nil, fmt.Errorf("wait: %w", err)
	}
	rows, err = db.Query(ctx, "SELECT id FROM sends WHERE room_id = $1 AND status IN ('queued', 'sending') ORDER BY id", roomID)
	if err != nil {
		return nil, nil, fmt.Errorf("wait: %w", err)
	}
	if sends, err = pgx.CollectRows(rows, pgx.RowTo[int64]); err != nil {
		return nil, nil, fmt.Errorf("wait: %w", err)
	}
	return out, sends, nil
}

// WaitIdle returns when no run of the room is open and the room has no pending agent post, looking
// every interval. When ctx ends first it returns a *StillOpenError naming the run, or else a
// *PendingPostsError naming the rows left. A question nobody answers keeps its run open for up to
// a day, so the caller bounds ctx.
func WaitIdle(ctx context.Context, db store.DB, roomID string, every time.Duration) error {
	for {
		run, err := store.OpenRun(context.WithoutCancel(ctx), db, roomID)
		if err != nil {
			return fmt.Errorf("wait: %w", err)
		}
		var out, sends []int64
		if run == nil {
			if out, sends, err = pendingPosts(context.WithoutCancel(ctx), db, roomID); err != nil {
				return err
			}
			if len(out) == 0 && len(sends) == 0 {
				return nil
			}
		}
		t := time.NewTimer(every)
		select {
		case <-ctx.Done():
			t.Stop()
			if run != nil {
				return &StillOpenError{Run: *run}
			}
			return &PendingPostsError{IDs: out, SendIDs: sends}
		case <-t.C:
		}
	}
}
