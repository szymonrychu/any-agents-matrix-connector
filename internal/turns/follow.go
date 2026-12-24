package turns

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

// errorText is the only error a chat ever sees.
const errorText = "Sorry, the agent could not answer that message."

// cancelTries is how often a run asks kagent to cancel its task before it ends without an answer.
// A task that goes on is cancelled when the next message finds it.
const cancelTries = 3

// The ends of a run, for the goroutine of the room.
var (
	errEnded    = errors.New("turns: the run has ended")
	errRequeued = errors.New("turns: the run has ended, its messages wait for another one")
)

// errDeadline is the cause of a context that ends with the time of a run.
var errDeadline = errors.New("turns: out of time")

// step returns the task of the run when it has ended or asks something new.
func (t *turn) step(ctx context.Context) (contract.Task, error) {
	if q, err := store.OpenQuestion(ctx, t.p, t.run.ID); err != nil {
		return contract.Task{}, err
	} else if q != nil { // left behind by an earlier process
		if err := t.question(ctx, *q); err != nil {
			return contract.Task{}, err
		}
	}
	answered, err := store.LastAnsweredAsk(ctx, t.p, t.run.ID)
	if err != nil {
		return contract.Task{}, err
	}
	t.typing.on(ctx)
	for {
		task, err := t.followUntilDeadline(ctx, answered)
		switch {
		case ctx.Err() != nil:
			return contract.Task{}, ctx.Err()
		case err == nil:
			return task, nil
		case errors.Is(err, errDeadline):
			return contract.Task{}, t.timeout(ctx)
		case errors.Is(err, contract.ErrUnavailable):
			if err := t.retryLater(ctx, err); err != nil {
				return contract.Task{}, err
			}
		default:
			return contract.Task{}, t.broken(ctx, err)
		}
	}
}

// followUntilDeadline is Follow, with errDeadline when the time of the run is over. A task that
// ended meanwhile, or while no process ran, is returned also after that time.
func (t *turn) followUntilDeadline(ctx context.Context, answered string) (contract.Task, error) {
	session, taskID := *t.run.SessionID, *t.run.TaskID
	if task, late, err := t.followBy(ctx, taskID, answered, *t.run.DeadlineAt); !late {
		return task, err
	}
	task, err := t.k.GetTask(ctx, t.agent, session, taskID)
	if err == nil && (task.State == contract.TaskCompleted || task.State == contract.TaskFailed || task.State == contract.TaskRejected) {
		return task, nil
	}
	return contract.Task{}, errDeadline
}

// followBy is Follow of a task of the run's session that gives up at the time by: late says so.
func (t *turn) followBy(ctx context.Context, taskID, answered string, by time.Time) (task contract.Task, late bool, err error) {
	left := by.Sub(t.clk.Now())
	if left <= 0 {
		return contract.Task{}, true, nil
	}
	fctx, cancel := context.WithCancelCause(ctx)
	timer, stop := t.clk.NewTimer(left)
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		select {
		case <-timer:
			cancel(errDeadline)
		case <-fctx.Done():
		}
	}()
	task, err = t.k.Follow(fctx, t.agent, *t.run.SessionID, taskID, answered)
	late = err != nil && errors.Is(context.Cause(fctx), errDeadline)
	stop()
	cancel(nil)
	<-watched
	return task, late, err
}

// timeout ends a run that used up its time. The task is cancelled first: a process that ends in
// between finds the time over again, and the same reason.
func (t *turn) timeout(ctx context.Context) error {
	t.typing.off(ctx)
	if err := t.cancelTask(ctx); err != nil {
		return err
	}
	return t.fail(ctx, reasonTimeout)
}

// broken ends a run whose task cannot be followed or answered.
func (t *turn) broken(ctx context.Context, err error) error {
	if errors.Is(err, contract.ErrNotFound) {
		return t.finish(ctx, ending{status: "failed", reason: reasonSessionGone, release: true, tell: true})
	}
	if err := t.cancelTask(ctx); err != nil {
		return err
	}
	return t.fail(ctx, reasonOf(err))
}

// cancelTask stops the task of the run. Its error is that of ctx only.
func (t *turn) cancelTask(ctx context.Context) error {
	for try := 1; ; try++ {
		err := t.k.Cancel(ctx, t.agent, *t.run.TaskID)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		t.log.Info("turn cancelled", slog.String("task", *t.run.TaskID), slog.Bool("ok", err == nil))
		if !errors.Is(err, contract.ErrUnavailable) || try == cancelTries {
			return nil
		}
		if err := t.sleep(ctx, period); err != nil {
			return err
		}
	}
}

// fail ends the run and tells the room that there is no answer.
func (t *turn) fail(ctx context.Context, reason string) error {
	return t.finish(ctx, ending{status: "failed", reason: reason, tell: true})
}

// requeue ends a run whose message kagent never took. Its messages are new again, and the room is
// free for another session.
func (t *turn) requeue(ctx context.Context, reason string) error {
	return t.finish(ctx, ending{status: "failed", reason: reason, release: true, requeue: true})
}

// ending says how a run ends.
type ending struct {
	status, reason string
	release        bool    // the session cannot be used any more: end its binding too
	bindingReason  string  // the reason of that, when it is not the run's
	requeue        bool    // the messages of the batch are new again
	answers        []int64 // messages taken as answers that are new again
	tell           bool    // post the error sentence
}

// finish ends the run with its messages, its open question and its reservation, all at once. It
// returns errEnded or errRequeued when that is done. The session lock keeps a send of the agent
// from slipping past the end.
func (t *turn) finish(ctx context.Context, end ending) error {
	now := t.clk.Now()
	err := store.InTx(ctx, t.p, func(tx pgx.Tx) error {
		if err := lockRun(ctx, tx, t.run.RoomID, t.run.SessionID); err != nil {
			return err
		}
		open, err := store.FinishRun(ctx, tx, t.run.ID, end.status, end.reason, now)
		if err != nil {
			return err
		}
		if !open {
			return errEnded
		}
		return t.finishRows(ctx, tx, end)
	})
	if err != nil {
		return err
	}
	if end.tell {
		t.outbox.Ring()
	}
	result := end.reason
	if result == "" {
		result = end.status
	}
	t.tm.Turn(result, now.Sub(t.run.StartedAt))
	t.log.Info("run ended", slog.String("result", result), slog.Duration("after", now.Sub(t.run.StartedAt).Round(time.Second)))
	t.typing.off(ctx)
	if end.requeue {
		return errRequeued
	}
	return errEnded
}

func (t *turn) finishRows(ctx context.Context, tx pgx.Tx, end ending) error {
	var err error
	switch {
	case end.requeue:
		_, err = store.RequeueRunRows(ctx, tx, t.run.ID)
	case end.status == "done":
		err = store.FinishRunRows(ctx, tx, t.run.ID, "handled", "")
	default:
		err = store.FinishRunRows(ctx, tx, t.run.ID, "failed", end.reason)
	}
	if err != nil {
		return err
	}
	if len(end.answers) > 0 {
		if err := store.RequeueAnswers(ctx, tx, t.run.ID, end.answers); err != nil {
			return err
		}
	}
	q, err := store.OpenQuestion(ctx, tx, t.run.ID)
	if err != nil {
		return err
	}
	if q != nil {
		if err := store.EndQuestion(ctx, tx, q.ID, "closed"); err != nil {
			return err
		}
	}
	if _, err := store.ReleaseReservation(ctx, tx, t.run.ID, reasonRunFailed); err != nil {
		return err
	}
	if end.release && t.run.SessionID != nil {
		b, err := store.ActiveBindingForRoom(ctx, tx, t.run.RoomID)
		if err != nil {
			return err
		}
		if b != nil && b.SessionID != nil && *b.SessionID == *t.run.SessionID {
			reason := end.bindingReason
			if reason == "" {
				reason = end.reason
			}
			if err := store.ReleaseBinding(ctx, tx, b.ID, reason); err != nil {
				return err
			}
		}
	}
	if end.tell {
		_, err = store.AddOutbound(ctx, tx, store.NewOutbound{RoomID: t.run.RoomID, Kind: "error", RunID: t.run.ID, Chunks: []string{errorText}})
	}
	return err
}
