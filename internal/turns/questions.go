package turns

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/anonymize"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/chunks"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/policy"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/prompt"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

// declineReason is what the agent hears when a tool waits for an approval.
const declineReason = "Approvals are not available in chat."

const (
	// questionTTL is how long a question waits for the room. kagent keeps a waiting task for 7 days.
	questionTTL = 24 * time.Hour
	// questionPoll is how often the task is read while a question waits, so that a cancel on
	// kagent's page or a deleted session ends the wait without a message in the room.
	questionPoll = 2 * time.Minute
)

// given is one entry of questions.answers: the message that answered, and what it says. With the
// message id the answer can become a normal message again when the session is gone.
type given struct {
	Message int64    `json:"message"`
	Answer  []string `json:"answer"`
}

// ask stores what the task waits for and sees it through. A question is stored together with its
// post and with the run's wait, so after a crash it is neither lost nor posted twice.
func (t *turn) ask(ctx context.Context, ask *contract.Ask) error {
	if ask == nil || (ask.Kind != contract.AskQuestion && ask.Kind != contract.AskApproval) {
		return t.refuseAsk(ctx, reasonUnknownAsk)
	}
	snap, err := t.src.Current(ctx)
	if err != nil {
		return err
	}
	chunkChars := snap.Limits().Turns.ReplyChunkChars
	for i, q := range ask.Questions {
		text := prompt.Question(q, i+1, len(ask.Questions))
		if snap.Room(t.run.RoomID).AnonymizeNames && len(anonymize.Disclosed(text)) > 0 {
			return t.refuseAsk(ctx, anonymize.Refusal)
		}
		if len(chunks.Split(text, chunkChars)) == 0 {
			return t.refuseAsk(ctx, reasonEmptyQuestion)
		}
	}
	payload, err := json.Marshal(ask)
	if err != nil {
		return err
	}
	var q store.Question
	err = store.InTx(ctx, t.p, func(tx pgx.Tx) error {
		var isNew bool
		if q, isNew, err = store.AddQuestion(ctx, tx, t.run.ID, ask.ID, ask.Kind, payload); err != nil || !isNew || len(ask.Questions) == 0 {
			return err
		}
		if err := store.SetRunWaiting(ctx, tx, t.run.ID, t.clk.Now()); err != nil {
			return err
		}
		return t.post(ctx, tx, chunkChars, q.ID, ask, 0)
	})
	if err != nil {
		return err
	}
	if q.Status != "open" { // kagent still shows an ask that has ended
		return t.sleep(ctx, period)
	}
	t.outbox.Ring()
	t.log.Info("the agent asks", slog.Int64("question", q.ID), slog.String("kind", q.Kind), slog.Int("questions", len(ask.Questions)))
	if err := t.reload(ctx); err != nil { // the time it waits since
		return err
	}
	return t.question(ctx, q)
}

// refuseAsk ends a turn that asks something the room cannot be asked.
func (t *turn) refuseAsk(ctx context.Context, reason string) error {
	if err := t.cancelTask(ctx); err != nil {
		return err
	}
	return t.fail(ctx, reason)
}

// post queues question n of an ask.
func (t *turn) post(ctx context.Context, tx pgx.Tx, chunkChars int, questionID int64, ask *contract.Ask, n int) error {
	text := prompt.Question(ask.Questions[n], n+1, len(ask.Questions))
	_, err := store.AddOutbound(ctx, tx, store.NewOutbound{
		RoomID: t.run.RoomID, Kind: "question", RunID: t.run.ID, QuestionID: questionID, QuestionIndex: n,
		Chunks: chunks.Split(text, chunkChars),
	})
	return err
}

// question works on a stored ask until kagent has the answers or does not want them any more. Then
// the run is running again, with the time of the wait added to its limit.
func (t *turn) question(ctx context.Context, q store.Question) error {
	var ask contract.Ask
	if err := json.Unmarshal(q.Payload, &ask); err != nil {
		return err
	}
	for q.NextIndex < len(ask.Questions) {
		t.typing.off(ctx)
		next, err := t.answerNext(ctx, q, &ask)
		if err != nil {
			return err
		}
		if next == nil {
			return nil
		}
		q = *next
	}
	t.typing.on(ctx)
	return t.deliver(ctx, q)
}

// answerNext waits for the message that answers the question q stands at, stores it and queues the
// next question. It returns nil when the task does not wait for this ask any more: somebody
// answered it in kagent's page, or it ended. The message stays new then, and so do the answers to
// the earlier questions of the ask, which kagent never got.
func (t *turn) answerNext(ctx context.Context, q store.Question, ask *contract.Ask) (*store.Question, error) {
	for {
		row, closed, err := t.nextAnswer(ctx, q)
		if err != nil {
			return nil, err
		}
		open := false
		if !closed {
			if _, open, err = t.openTask(ctx, q); err != nil {
				return nil, err
			}
		}
		if !open {
			answers, err := answersOf(q)
			if err != nil {
				return nil, err
			}
			return nil, t.resume(ctx, q, "closed", messageIDs(answers))
		}
		snap, err := t.src.Current(ctx)
		if err != nil {
			return nil, err
		}
		answer, err := json.Marshal(given{
			Message: row.ID,
			Answer:  prompt.ParseAnswer(ask.Questions[q.NextIndex], policy.StripMention(deref(row.Body), t.id.SelfIDs(), snap.Room(t.run.RoomID).AgentAliases)),
		})
		if err != nil {
			return nil, err
		}
		taken, more := false, q.NextIndex+1 < len(ask.Questions)
		err = store.InTx(ctx, t.p, func(tx pgx.Tx) error {
			if taken, err = store.TakeAnswer(ctx, tx, q.ID, t.run.ID, row.ID, answer); err != nil || !taken || !more {
				return err
			}
			return t.post(ctx, tx, snap.Limits().Turns.ReplyChunkChars, q.ID, ask, q.NextIndex+1)
		})
		if err != nil {
			return nil, err
		}
		if !taken { // redacted or ignored meanwhile
			continue
		}
		t.log.Info("question answered", slog.Int64("question", q.ID), slog.Int("index", q.NextIndex), slog.Int64("message", row.ID))
		if more {
			t.outbox.Ring()
		}
		next, err := store.OpenQuestion(ctx, t.p, t.run.ID)
		if err == nil && next == nil {
			err = errors.New("turns: the open question is gone")
		}
		return next, err
	}
}

// nextAnswer waits for a new message that came after the question was posted. Older ones wait
// for the next turn. closed says that the task does not wait for this ask any more. A question
// that nobody answers within questionTTL ends the run.
func (t *turn) nextAnswer(ctx context.Context, q store.Question) (row *store.Inbound, closed bool, err error) {
	expires := t.clk.Now().Add(questionTTL)
	if t.run.WaitingSince != nil {
		expires = t.run.WaitingSince.Add(questionTTL)
	}
	polled := t.clk.Now()
	for {
		at, failed, err := store.QuestionPosted(ctx, t.p, q)
		if err != nil {
			return nil, false, err
		}
		if failed { // nobody can answer what nobody can read
			return nil, false, t.refuseAsk(ctx, reasonQuestionNotPosted)
		}
		if at != nil {
			if row, err := store.NextAnswer(ctx, t.p, t.run.RoomID, *at); err != nil || row != nil {
				return row, false, err
			}
		}
		now := t.clk.Now()
		if !now.Before(expires) {
			return nil, false, t.expireQuestion(ctx, q)
		}
		if now.Sub(polled) >= questionPoll {
			polled = now
			if _, open, err := t.openTask(ctx, q); err != nil || !open {
				return nil, !open, err
			}
		}
		tick, stop := t.clk.NewTimer(period)
		select {
		case <-ctx.Done():
			stop()
			return nil, false, ctx.Err()
		case <-t.wake:
		case <-tick:
		}
		stop()
	}
}

// expireQuestion ends a run whose question nobody answered in time. The answers given to its
// earlier questions are new messages again.
func (t *turn) expireQuestion(ctx context.Context, q store.Question) error {
	answers, err := answersOf(q)
	if err != nil {
		return err
	}
	if err := t.cancelTask(ctx); err != nil {
		return err
	}
	return t.finish(ctx, ending{status: "failed", reason: reasonQuestionExpired, tell: true, answers: messageIDs(answers)})
}

// openTask reads the task and tells whether it still waits for this ask. When the session is gone
// the run ends, and what the room has answered so far starts a turn in a new session.
func (t *turn) openTask(ctx context.Context, q store.Question) (contract.Task, bool, error) {
	for {
		task, err := t.k.GetTask(ctx, t.agent, *t.run.SessionID, *t.run.TaskID)
		switch {
		case ctx.Err() != nil:
			return contract.Task{}, false, ctx.Err()
		case err == nil:
			return task, task.State == contract.TaskInputRequired && task.Ask != nil && task.Ask.ID == q.AskID, nil
		case errors.Is(err, contract.ErrUnavailable):
			if err := t.retryLater(ctx, err); err != nil {
				return contract.Task{}, false, err
			}
		case errors.Is(err, contract.ErrNotFound) && q.Kind == contract.AskQuestion:
			return contract.Task{}, false, t.sessionLost(ctx, q)
		default:
			return contract.Task{}, false, t.broken(ctx, err)
		}
	}
}

// sessionLost ends a run whose session was deleted while a question waited. No error is posted: the
// answers are new messages again.
func (t *turn) sessionLost(ctx context.Context, q store.Question) error {
	answers, err := answersOf(q)
	if err != nil {
		return err
	}
	return t.finish(ctx, ending{status: "failed", reason: reasonSessionGone, release: true, answers: messageIDs(answers)})
}

// deliver gives kagent the answers, or the refusal of an approval. kagent does not know a repeated
// answer, so before each try the task must still wait for this ask.
func (t *turn) deliver(ctx context.Context, q store.Question) error {
	answers, err := answersOf(q)
	if err != nil {
		return err
	}
	for {
		task, open, err := t.openTask(ctx, q)
		if err != nil {
			return err
		}
		if !open {
			if q.AnsweredAt == nil && q.Kind == contract.AskQuestion {
				// Not our doing: it was answered elsewhere or the turn ended.
				return t.resume(ctx, q, "closed", messageIDs(answers))
			}
			return t.resume(ctx, q, "answered", nil)
		}
		if q.AnsweredAt == nil {
			now := t.clk.Now()
			if err := store.MarkAnswerTried(ctx, t.p, q.ID, now); err != nil {
				return err
			}
			q.AnsweredAt = &now
		}
		if q.Kind == contract.AskApproval {
			_, err = t.k.Decline(ctx, t.agent, task, q.MessageID.String(), declineReason)
		} else {
			values := make([][]string, len(answers))
			for i, a := range answers {
				values[i] = a.Answer
			}
			_, err = t.k.Answer(ctx, t.agent, task, q.MessageID.String(), values)
		}
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case err == nil, errors.Is(err, contract.ErrAnswerTooLarge): // taken in both cases
			return t.resume(ctx, q, "answered", nil)
		case errors.Is(err, contract.ErrUnavailable), errors.Is(err, contract.ErrBusy):
			if err := t.retryLater(ctx, err); err != nil {
				return err
			}
		case errors.Is(err, contract.ErrNotFound) && q.Kind == contract.AskQuestion:
			return t.sessionLost(ctx, q)
		default:
			return t.broken(ctx, err)
		}
	}
}

// resume ends the ask and lets the run go on. The messages in requeue are new again.
func (t *turn) resume(ctx context.Context, q store.Question, status string, requeue []int64) error {
	err := store.InTx(ctx, t.p, func(tx pgx.Tx) error {
		if err := store.EndQuestion(ctx, tx, q.ID, status); err != nil {
			return err
		}
		if len(requeue) > 0 {
			if err := store.RequeueAnswers(ctx, tx, t.run.ID, requeue); err != nil {
				return err
			}
		}
		return store.SetRunResumed(ctx, tx, t.run.ID, t.clk.Now())
	})
	if err != nil {
		return err
	}
	t.log.Info("the ask has ended", slog.Int64("question", q.ID), slog.String("status", status))
	return t.reload(ctx)
}

func answersOf(q store.Question) ([]given, error) {
	var answers []given
	err := json.Unmarshal(q.Answers, &answers)
	return answers, err
}

func messageIDs(answers []given) []int64 {
	ids := make([]int64, len(answers))
	for i, a := range answers {
		ids[i] = a.Message
	}
	return ids
}
