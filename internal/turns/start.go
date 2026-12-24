package turns

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/crash"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

// lockedAfter is how long a session may refuse messages without working on anything before it is
// reverted, and after that before it is replaced.
const lockedAfter = 2 * time.Minute

// turn is an open run at work. Only its goroutine changes the run.
type turn struct {
	*Engine
	run      store.Run
	agent    contract.AgentRef
	wake     contract.Wake
	log      *slog.Logger
	typing   *typing
	loggedAt time.Time // when the run last said that kagent cannot be reached
	// limit is the longest the turn may take: the limit of its room, else of its agent, else of the
	// connector, resolved once when the goroutine of the turn starts. The same value counts for the
	// wait for a free session and, once kagent takes the message, is stored as the deadline of the
	// run; a change of the settings never moves a turn that has started. The schema keeps the
	// deadline only from acceptance on, so before that a restart resolves the limit again from the
	// settings.
	limit time.Duration
}

// createSession makes the session of a first run and binds the room to it. The stored request id
// gives the same session each time.
func (t *turn) createSession(ctx context.Context) error {
	for {
		session, err := t.k.CreateSession(ctx, t.agent, t.run.RequestID.String(), fmt.Sprintf("mx-%d", t.run.ID))
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case errors.Is(err, contract.ErrUnavailable) && t.startOver(t.run.StartedAt.Add(t.limit)):
			return t.fail(ctx, reasonTimeout)
		case errors.Is(err, contract.ErrUnavailable):
			if err := t.retryLater(ctx, err); err != nil {
				return err
			}
			continue
		case err != nil: // also when the session of this request id was deleted since
			return t.fail(ctx, reasonRejected)
		}
		crash.Point("after-create-session")
		err = store.InTx(ctx, t.p, func(tx pgx.Tx) error {
			if err := lockRun(ctx, tx, t.run.RoomID, &session); err != nil {
				return err
			}
			if err := store.FillBinding(ctx, tx, t.run.ID, session, t.run.Agent); err != nil {
				return err
			}
			return store.SetRunSession(ctx, tx, t.run.ID, session)
		})
		if errors.Is(err, store.ErrNoReservation) || errors.Is(err, store.ErrSessionBound) {
			// The room is not reserved for this run any more. Nothing was sent yet.
			return t.requeue(ctx, reasonNoReservation)
		}
		if err != nil {
			return err
		}
		t.run.SessionID = &session
		crash.Point("after-session-stored")
		return nil
	}
}

// send gives the stored prompt to kagent and stores the task that it started. The call can wait
// about a minute for a free worker; the run stays in starting and typing is shown. The message id
// is always the stored one, which never starts a second turn.
func (t *turn) send(ctx context.Context) error {
	t.typing.on(ctx)
	taskID, err := t.sendPrompt(ctx)
	if err != nil {
		return err
	}
	crash.Point("after-send-accepted")
	now := t.clk.Now()
	if err := store.SetRunAccepted(ctx, t.p, t.run.ID, taskID, now, now.Add(t.limit)); err != nil {
		return err
	}
	crash.Point("after-task-stored")
	t.log.Info("turn started", slog.String("session", t.run.SessionID.String()), slog.String("task", taskID))
	return t.reload(ctx)
}

// sendPrompt sends until kagent has taken the message. The task id is empty when the message was
// taken but its turn has ended and cannot be found.
func (t *turn) sendPrompt(ctx context.Context) (taskID string, err error) {
	busy := &busySession{foreign: map[string]bool{}, deadline: t.run.StartedAt.Add(t.limit)}
	for {
		if busy.task == "" && t.startOver(busy.deadline) {
			// Nothing was started, or kagent does not tell: the run ends like one that took too long.
			return "", t.fail(ctx, reasonTimeout)
		}
		task, err := t.k.Send(ctx, t.agent, *t.run.SessionID, t.run.MessageID.String(), deref(t.run.Prompt))
		switch {
		case ctx.Err() != nil:
			return "", ctx.Err()
		case err == nil:
			return t.ownTask(ctx, task.ID, busy)
		case errors.Is(err, contract.ErrAnswerTooLarge):
			return t.findTask(ctx, busy)
		case errors.Is(err, contract.ErrNotAccepted), errors.Is(err, contract.ErrUnavailable):
			err = t.retryLater(ctx, err)
		case errors.Is(err, contract.ErrNotFound):
			err = t.sessionGone(ctx)
		case errors.Is(err, contract.ErrBusy):
			err = t.waitBusy(ctx, busy)
		default:
			err = t.fail(ctx, reasonRejected)
		}
		if err != nil {
			return "", err
		}
	}
}

// startOver tells whether the time to start the turn is over.
func (t *turn) startOver(deadline time.Time) bool { return !t.clk.Now().Before(deadline) }

// sessionGone ends a run whose session kagent does not know. The messages go to a new session,
// unless the session is the new one already: then kagent loses sessions, and the run fails rather
// than making sessions in a loop.
func (t *turn) sessionGone(ctx context.Context) error {
	if t.run.Kind == "first" {
		return t.finish(ctx, ending{status: "failed", reason: reasonSessionGone, release: true, tell: true})
	}
	return t.requeue(ctx, reasonSessionGone)
}

// ownTask returns the id of the task unless it belongs to another turn. The answer to a message
// that was sent before can name the newest task of the session instead of the message's own. Then
// ours has ended: a session runs one turn at a time.
func (t *turn) ownTask(ctx context.Context, taskID string, busy *busySession) (string, error) {
	owner, err := store.RunOfTask(ctx, t.p, taskID)
	if err != nil {
		return "", err
	}
	if busy.foreign[taskID] || (owner != nil && owner.ID != t.run.ID) {
		return "", nil
	}
	return taskID, nil
}

// findTask finds the task of a message that kagent took with an answer too large to read. The
// message is not sent again.
func (t *turn) findTask(ctx context.Context, busy *busySession) (string, error) {
	for {
		task, active, err := t.k.ActiveTask(ctx, t.agent, *t.run.SessionID)
		switch {
		case ctx.Err() != nil:
			return "", ctx.Err()
		case err == nil && active:
			return t.ownTask(ctx, task.ID, busy)
		case err == nil:
			return "", nil
		case errors.Is(err, contract.ErrUnavailable) && t.startOver(busy.deadline):
			return "", t.fail(ctx, reasonTimeout)
		case errors.Is(err, contract.ErrUnavailable):
			if err := t.retryLater(ctx, err); err != nil {
				return "", err
			}
		case errors.Is(err, contract.ErrAnswerTooLarge):
			return "", t.fail(ctx, reasonAnswerTooLarge)
		default:
			return "", t.fail(ctx, reasonOf(err))
		}
	}
}

// busySession is what a run knows about a session that refuses its message.
type busySession struct {
	foreign  map[string]bool // tasks of somebody else, seen while the message was refused
	since    time.Time       // when it was first seen refusing without a task, or was reverted
	reverted bool
	deadline time.Time // when the run gives up starting: its start, or the first sight of a foreign task, plus the run time
	task     string    // the foreign task waited for, and when it was first seen
	seen     time.Time
}

// waitBusy waits a while for a session that refuses the message. With an active task somebody
// writes in kagent's page: the room waits for the end of that task. Without one the session is
// locked: it is reverted once after two minutes, and replaced after two more.
func (t *turn) waitBusy(ctx context.Context, busy *busySession) error {
	task, active, err := t.k.ActiveTask(ctx, t.agent, *t.run.SessionID)
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.Is(err, contract.ErrNotFound):
		return t.sessionGone(ctx)
	case err != nil && !errors.Is(err, contract.ErrAnswerTooLarge):
		return t.retryLater(ctx, err)
	case active:
		return t.waitTask(ctx, task.ID, busy)
	}
	busy.task = ""
	now := t.clk.Now()
	switch {
	case busy.since.IsZero():
		busy.since = now
	case now.Sub(busy.since) < lockedAfter:
	case busy.reverted:
		return t.requeue(ctx, reasonSessionLocked)
	default:
		err := t.k.RevertSession(ctx, *t.run.SessionID)
		if errors.Is(err, contract.ErrUnavailable) {
			return t.retryLater(ctx, err)
		}
		t.log.Warn("locked session reverted", slog.String("session", t.run.SessionID.String()), slog.Bool("ok", err == nil))
		busy.reverted, busy.since = true, now
	}
	return t.sleep(ctx, period)
}

// waitTask waits for a task that is not the run's. One that belongs to a run that has ended is a
// leftover of ours, which its own cancel did not reach: it is cancelled.
func (t *turn) waitTask(ctx context.Context, taskID string, busy *busySession) error {
	busy.since, busy.reverted = time.Time{}, false
	owner, err := store.RunOfTask(ctx, t.p, taskID)
	if err != nil {
		return err
	}
	if owner != nil && owner.FinishedAt != nil {
		err := t.k.Cancel(ctx, t.agent, taskID)
		t.log.Info("leftover turn cancelled", slog.String("task", taskID), slog.Int64("of_run", owner.ID), slog.Bool("ok", err == nil))
		return t.sleep(ctx, period)
	}
	now := t.clk.Now()
	if !busy.foreign[taskID] {
		busy.foreign[taskID] = true
		t.log.Info("waiting for a turn that was started elsewhere", slog.String("session", t.run.SessionID.String()), slog.String("task", taskID))
	}
	if busy.task != taskID {
		busy.task, busy.seen = taskID, now
		if by := now.Add(t.limit); by.After(busy.deadline) {
			busy.deadline = by
		}
	}
	// A task that is not ours, also our own one that a crash made unknown, is waited for as long
	// as a run may take. Then the messages go to a new session: this one is not free.
	by := busy.seen.Add(t.limit)
	if t.startOver(by) {
		return t.finish(ctx, ending{status: "failed", reason: reasonTimeout, release: true, bindingReason: reasonSessionBusy, requeue: true})
	}
	task, late, err := t.followBy(ctx, taskID, "", by)
	switch {
	case late:
		return nil
	case err != nil || task.State == contract.TaskInputRequired: // its question is asked on the page
		return t.sleep(ctx, period)
	}
	busy.task = ""
	return nil
}

// retryLater waits before a call is tried again, and says so once a minute.
func (t *turn) retryLater(ctx context.Context, err error) error {
	if now := t.clk.Now(); t.loggedAt.IsZero() || now.Sub(t.loggedAt) >= logEvery {
		t.loggedAt = now
		t.log.Warn("kagent unavailable, trying again", slog.String("reason", reasonOf(err)))
	}
	return t.sleep(ctx, period)
}

// reasonOf is the code of an error of kagent. The text of the error stays out of log and database:
// kagent writes it.
func reasonOf(err error) string {
	for _, known := range []struct {
		err  error
		code string
	}{
		{contract.ErrBusy, "busy"}, {contract.ErrNotFound, reasonSessionGone}, {contract.ErrNotAccepted, "not_accepted"},
		{contract.ErrUnavailable, "unavailable"}, {contract.ErrAnswerTooLarge, reasonAnswerTooLarge},
	} {
		if errors.Is(err, known.err) {
			return known.code
		}
	}
	return reasonRejected
}

// reload reads the run again after a step that changed it.
func (t *turn) reload(ctx context.Context) error {
	run, err := store.OpenRun(ctx, t.p, t.run.RoomID)
	if err != nil {
		return err
	}
	if run == nil || run.ID != t.run.ID {
		return errEnded
	}
	t.run = *run
	return nil
}
