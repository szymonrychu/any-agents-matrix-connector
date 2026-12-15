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

// WaitIdle returns when no run of the room is open, looking every interval. When ctx ends first
// it returns a *StillOpenError naming the run. A question nobody answers keeps its run open for
// up to a day, so the caller bounds ctx.
func WaitIdle(ctx context.Context, db store.DB, roomID string, every time.Duration) error {
	for {
		run, err := store.OpenRun(context.WithoutCancel(ctx), db, roomID)
		if err != nil {
			return fmt.Errorf("wait: %w", err)
		}
		if run == nil {
			return nil
		}
		t := time.NewTimer(every)
		select {
		case <-ctx.Done():
			t.Stop()
			return &StillOpenError{Run: *run}
		case <-t.C:
		}
	}
}
