package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// AddQuestion stores an ask of a run once: isNew is false when the run has it already, and the
// stored row is returned then.
func AddQuestion(ctx context.Context, db DB, runID int64, askID, kind string, payload json.RawMessage) (q Question, isNew bool, err error) {
	added, err := maybe[Question](ctx, db, `
		INSERT INTO questions (run_id, ask_id, kind, payload) VALUES ($1, $2, $3, $4)
		ON CONFLICT (run_id, ask_id) DO NOTHING RETURNING *`, runID, askID, kind, payload)
	if err != nil {
		return Question{}, false, err
	}
	if added != nil {
		return *added, true, nil
	}
	q, err = one[Question](ctx, db, "SELECT * FROM questions WHERE run_id = $1 AND ask_id = $2", runID, askID)
	return q, false, err
}

// OpenQuestion returns the ask that the run is busy with, nil without one.
func OpenQuestion(ctx context.Context, db DB, runID int64) (*Question, error) {
	return maybe[Question](ctx, db, "SELECT * FROM questions WHERE run_id = $1 AND status = 'open' ORDER BY id DESC LIMIT 1", runID)
}

// LastAnsweredAsk returns the ask id of the newest ask of the run that has ended, else empty.
func LastAnsweredAsk(ctx context.Context, db DB, runID int64) (string, error) {
	q, err := maybe[Question](ctx, db, "SELECT * FROM questions WHERE run_id = $1 AND status <> 'open' ORDER BY id DESC LIMIT 1", runID)
	if err != nil || q == nil {
		return "", err
	}
	return q.AskID, nil
}

// QuestionPosted looks at the post of the question that q stands at. at is the time of the first
// try to post it, nil before that, and is kept as posted_at: no answer is older. failed says that
// a part of the post cannot reach the room.
func QuestionPosted(ctx context.Context, db DB, q Question) (at *time.Time, failed bool, err error) {
	err = db.QueryRow(ctx, `
		SELECT min(COALESCE(first_try_at, sent_at)), COALESCE(bool_or(status = 'failed'), false)
		FROM outbound WHERE run_id = $1 AND kind = 'question' AND starts_with(txn_id, $2)`,
		q.RunID, fmt.Sprintf("kmc-q%d-%d-", q.ID, q.NextIndex)).Scan(&at, &failed)
	if err != nil || at == nil || q.PostedAt != nil {
		return at, failed, err
	}
	_, err = db.Exec(ctx, "UPDATE questions SET posted_at = $2 WHERE id = $1 AND status = 'open'", q.ID, at)
	return at, failed, err
}

// NextAnswer returns the oldest new message of the room that arrived after the given time, nil
// without one.
func NextAnswer(ctx context.Context, db DB, roomID string, after time.Time) (*Inbound, error) {
	return maybe[Inbound](ctx, db, "SELECT * FROM inbound WHERE room_id = $1 AND status = 'new' AND received_at > $2 ORDER BY id LIMIT 1", roomID, after)
}

// TakeAnswer makes a new message the answer to the question that q stands at, and moves q to the
// next one, which is not posted yet. False means that the message is not new any more. It needs a
// transaction.
func TakeAnswer(ctx context.Context, db DB, questionID, runID, inboundID int64, answer json.RawMessage) (bool, error) {
	tag, err := db.Exec(ctx, "UPDATE inbound SET status = 'handled', run_id = $2 WHERE id = $1 AND status = 'new'", inboundID, runID)
	if err != nil || tag.RowsAffected() == 0 {
		return false, err
	}
	_, err = db.Exec(ctx, `
		UPDATE questions SET answers = answers || jsonb_build_array($2::jsonb), next_index = next_index + 1, posted_at = NULL
		WHERE id = $1 AND status = 'open'`, questionID, answer)
	return err == nil, err
}

// RequeueAnswers makes messages that a run took as answers new again.
func RequeueAnswers(ctx context.Context, db DB, runID int64, inboundIDs []int64) error {
	_, err := db.Exec(ctx, "UPDATE inbound SET status = 'new', run_id = NULL WHERE run_id = $1 AND status = 'handled' AND id = ANY($2)", runID, inboundIDs)
	return err
}

// MarkAnswerTried notes when the answers were first sent. It is written before the call, so a
// process that finds it knows that kagent may have them.
func MarkAnswerTried(ctx context.Context, db DB, id int64, at time.Time) error {
	_, err := db.Exec(ctx, "UPDATE questions SET answered_at = COALESCE(answered_at, $2) WHERE id = $1", id, at)
	return err
}

// EndQuestion ends an open ask: answered when kagent has the answers, closed when nobody needs
// them any more.
func EndQuestion(ctx context.Context, db DB, id int64, status string) error {
	if status != "answered" && status != "closed" {
		return errors.New("questions: an ask ends as answered or closed")
	}
	_, err := db.Exec(ctx, "UPDATE questions SET status = $2 WHERE id = $1 AND status = 'open'", id, status)
	return err
}
