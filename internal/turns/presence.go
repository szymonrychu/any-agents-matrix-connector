package turns

import (
	"context"
	"log/slog"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/errkind"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

// typing shows the typing notice of a turn, which expires after 30 s, again every 3 s. Only the
// goroutine of the turn calls its methods. A failure is logged and changes nothing.
type typing struct {
	e      *Engine
	roomID string // a copy: the turn changes its run while the notice is refreshed
	log    *slog.Logger
	cancel context.CancelFunc // nil while the notice is off
	done   chan struct{}
}

// on shows the notice and returns when that was tried.
func (y *typing) on(ctx context.Context) {
	if y.cancel != nil {
		return
	}
	ctx, y.cancel = context.WithCancel(ctx)
	y.done = make(chan struct{})
	y.set(ctx, true)
	go func() {
		defer close(y.done)
		for y.e.sleep(ctx, period) == nil {
			y.set(ctx, true)
		}
	}()
}

// off hides the notice.
func (y *typing) off(ctx context.Context) {
	if y.cancel != nil {
		y.stop()
		y.set(ctx, false)
	}
}

// stop ends the goroutine without a word to the room, as the end of the process does.
func (y *typing) stop() {
	if y.cancel != nil {
		y.cancel()
		<-y.done
		y.cancel = nil
	}
}

func (y *typing) set(ctx context.Context, on bool) {
	if err := y.e.m.Typing(ctx, y.roomID, on); err != nil && ctx.Err() == nil {
		y.log.Warn("typing failed", slog.Bool("on", on), slog.String("error", errkind.Of(err)))
	}
}

// receipt marks the batch as read, once, when kagent has taken it. A failure is logged and not
// tried again.
func (t *turn) receipt(ctx context.Context) error {
	if t.run.ReceiptSent {
		return nil
	}
	rows, err := store.RunRows(ctx, t.p, t.run.ID)
	if err != nil {
		return err
	}
	if len(rows) > 0 {
		if err := t.m.MarkRead(ctx, t.run.RoomID, newest(rows).EventID); ctx.Err() != nil {
			return ctx.Err()
		} else if err != nil {
			t.log.Warn("receipt failed", slog.String("error", errkind.Of(err)))
		}
	}
	if err := store.SetRunReceiptSent(ctx, t.p, t.run.ID); err != nil {
		return err
	}
	t.run.ReceiptSent = true
	return nil
}

// newest returns the message with the newest time of its sender; one without a time is the
// oldest, and the later stored one wins a tie. The rows are in the order they were stored.
func newest(rows []store.Inbound) store.Inbound {
	best := rows[0]
	for _, r := range rows[1:] {
		if best.OriginTS == nil || (r.OriginTS != nil && !r.OriginTS.Before(*best.OriginTS)) {
			best = r
		}
	}
	return best
}
