package turns

import (
	"context"
	"sync"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/crash"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

// recover starts every open run that has no goroutine: after a start of the process, and after an
// error of the database that ended one.
func (e *Engine) recover(ctx context.Context, wg *sync.WaitGroup) error {
	runs, err := store.OpenRuns(ctx, e.p)
	if err != nil {
		return err
	}
	for _, run := range runs {
		e.startRoom(ctx, wg, run.RoomID)
	}
	return nil
}

// work goes on with the run at the first step whose result is not stored. Every step may be
// repeated: it uses the ids and the prompt that were stored when the run was opened.
func (t *turn) work(ctx context.Context) error {
	agent, err := contract.ParseAgentRef(t.run.Agent)
	if err != nil {
		return t.fail(ctx, reasonBadAgent)
	}
	t.agent = agent
	if t.run.Status == "starting" {
		if t.run.SessionID == nil {
			if err := t.createSession(ctx); err != nil {
				return err
			}
		}
		if err := t.send(ctx); err != nil {
			return err
		}
	}
	if err := t.receipt(ctx); err != nil {
		return err
	}
	if t.run.TaskID == nil {
		return t.finish(ctx, ending{status: "done"}) // the turn ended before its task was found
	}
	for {
		task, err := t.step(ctx)
		if err != nil {
			return err
		}
		if task.State == contract.TaskCompleted {
			crash.Point("after-task-done")
		}
		switch task.State {
		case contract.TaskCompleted:
			return t.finish(ctx, ending{status: "done"})
		case contract.TaskCanceled:
			return t.fail(ctx, reasonCancelled)
		case contract.TaskFailed, contract.TaskRejected:
			return t.fail(ctx, reasonTurnFailed)
		case contract.TaskInputRequired:
			if err := t.ask(ctx, task.Ask); err != nil {
				return err
			}
		}
	}
}
