package store

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// NewRun is a turn to open. Kind is first (a new session) or follow.
type NewRun struct {
	RoomID, Agent, Kind string
	SessionID           *uuid.UUID
	At                  time.Time
}

// CreateRun opens a run in status starting, with a new request id and message id. It fails when
// the room has an open run.
func CreateRun(ctx context.Context, db DB, n NewRun) (Run, error) {
	return one[Run](ctx, db, `
		INSERT INTO runs (room_id, agent, kind, status, session_id, started_at) VALUES ($1, $2, $3, 'starting', $4, $5)
		RETURNING *`, n.RoomID, n.Agent, n.Kind, n.SessionID, n.At)
}

// OpenRuns returns every run in status starting, running or waiting, oldest first.
func OpenRuns(ctx context.Context, db DB) ([]Run, error) {
	rows, err := db.Query(ctx, "SELECT * FROM runs WHERE status IN ('starting', 'running', 'waiting') ORDER BY id")
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByName[Run])
}

// LastEndedRuns returns the newest run that ended in each room.
func LastEndedRuns(ctx context.Context, db DB) (map[string]Run, error) {
	rows, err := db.Query(ctx, `SELECT DISTINCT ON (room_id) * FROM runs WHERE status IN ('done', 'failed') AND finished_at IS NOT NULL
		ORDER BY room_id, finished_at DESC, id DESC`)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByName[Run])
	out := make(map[string]Run, len(list))
	for _, r := range list {
		out[r.RoomID] = r
	}
	return out, err
}

// RunOfTask returns the run that a kagent task belongs to, nil without one.
func RunOfTask(ctx context.Context, db DB, taskID string) (*Run, error) {
	return maybe[Run](ctx, db, "SELECT * FROM runs WHERE task_id = $1 ORDER BY id DESC LIMIT 1", taskID)
}

// HasOtherRun tells whether the session has a run in the room other than except, in any status.
func HasOtherRun(ctx context.Context, db DB, session uuid.UUID, roomID string, except int64) (bool, error) {
	var found bool
	err := db.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM runs WHERE session_id = $1 AND room_id = $2 AND id <> $3)",
		session, roomID, except).Scan(&found)
	return found, err
}

// CountFirstRuns counts the first turns at work. One that waits for an answer does not count.
func CountFirstRuns(ctx context.Context, db DB) (int, error) {
	var n int
	err := db.QueryRow(ctx, "SELECT count(*) FROM runs WHERE kind = 'first' AND status IN ('starting', 'running')").Scan(&n)
	return n, err
}

// The steps of a run. Each is stored only while the run is in the status the step belongs to, so
// nothing changes a run that has ended.

// SetRunPrompt stores the text that the run sends.
func SetRunPrompt(ctx context.Context, db DB, id int64, prompt string) error {
	_, err := db.Exec(ctx, "UPDATE runs SET prompt = $2 WHERE id = $1 AND status = 'starting'", id, prompt)
	return err
}

// SetRunSession stores the session of a first run.
func SetRunSession(ctx context.Context, db DB, id int64, session uuid.UUID) error {
	_, err := db.Exec(ctx, "UPDATE runs SET session_id = $2 WHERE id = $1 AND status = 'starting'", id, session)
	return err
}

// SetRunAccepted stores the task that kagent started, empty when only the start is known, and
// the time until which it may work. The run is running.
func SetRunAccepted(ctx context.Context, db DB, id int64, taskID string, at, deadline time.Time) error {
	_, err := db.Exec(ctx, `
		UPDATE runs SET status = 'running', task_id = $2, accepted_at = $3, deadline_at = $4
		WHERE id = $1 AND status = 'starting'`, id, nilIfEmpty(taskID), at, deadline)
	return err
}

// SetRunReceiptSent notes that the read receipt of the batch was sent.
func SetRunReceiptSent(ctx context.Context, db DB, id int64) error {
	_, err := db.Exec(ctx, "UPDATE runs SET receipt_sent = true WHERE id = $1", id)
	return err
}

// SetRunWaiting notes that the run waits for an answer from the room.
func SetRunWaiting(ctx context.Context, db DB, id int64, at time.Time) error {
	_, err := db.Exec(ctx, "UPDATE runs SET status = 'waiting', waiting_since = $2 WHERE id = $1 AND status = 'running'", id, at)
	return err
}

// SetRunResumed notes that the agent works again. Its deadline moves by the time it waited.
func SetRunResumed(ctx context.Context, db DB, id int64, at time.Time) error {
	_, err := db.Exec(ctx, `
		UPDATE runs SET status = 'running', deadline_at = deadline_at + ($2 - waiting_since), waiting_since = NULL
		WHERE id = $1 AND status = 'waiting'`, id, at)
	return err
}

// FinishRun ends an open run as done or failed. False means that it had ended already.
func FinishRun(ctx context.Context, db DB, id int64, status, reason string, at time.Time) (bool, error) {
	if status != "done" && status != "failed" {
		return false, errors.New("runs: a run ends as done or failed")
	}
	tag, err := db.Exec(ctx, `
		UPDATE runs SET status = $2, reason = $3, finished_at = $4
		WHERE id = $1 AND status IN ('starting', 'running', 'waiting')`, id, status, nilIfEmpty(reason), at)
	return tag.RowsAffected() == 1, err
}

// ReleaseReservation ends the reservation of a run that got no session. A binding with its
// session stays. True when there was a reservation.
func ReleaseReservation(ctx context.Context, db DB, runID int64, reason string) (bool, error) {
	tag, err := db.Exec(ctx, `
		UPDATE bindings SET released_at = now(), release_reason = $2
		WHERE run_id = $1 AND session_id IS NULL AND released_at IS NULL`, runID, reason)
	return tag.RowsAffected() > 0, err
}

// RoomsReady returns the rooms that have new messages and no open run, the one with the oldest
// message first.
func RoomsReady(ctx context.Context, db DB) ([]string, error) {
	rows, err := db.Query(ctx, `
		SELECT room_id FROM inbound i WHERE status = 'new'
		  AND NOT EXISTS (SELECT 1 FROM runs r WHERE r.room_id = i.room_id AND r.status IN ('starting', 'running', 'waiting'))
		GROUP BY room_id ORDER BY min(id)`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// ClaimRoom gives the oldest new messages of the room to the run and returns them, oldest first:
// at most maxRows, and no more body bytes than maxBytes, but always the oldest one. The rest stays
// new, in order, for the next run.
func ClaimRoom(ctx context.Context, db DB, roomID string, runID int64, maxRows, maxBytes int) ([]Inbound, error) {
	rows, err := db.Query(ctx, `
		WITH queue AS (
			SELECT id, row_number() OVER w AS n, sum(COALESCE(octet_length(body), 0)) OVER w AS bytes
			FROM inbound WHERE room_id = $1 AND status = 'new' WINDOW w AS (ORDER BY id)),
		claimed AS (
			UPDATE inbound SET status = 'in-progress', run_id = $2
			WHERE id IN (SELECT id FROM queue WHERE n = 1 OR (n <= $3 AND bytes <= $4)) AND status = 'new' RETURNING *)
		SELECT * FROM claimed ORDER BY id`, roomID, runID, maxRows, maxBytes)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByName[Inbound])
}

// NewRows returns the new messages of a room, oldest first.
func NewRows(ctx context.Context, db DB, roomID string) ([]Inbound, error) {
	rows, err := db.Query(ctx, "SELECT * FROM inbound WHERE room_id = $1 AND status = 'new' ORDER BY id", roomID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByName[Inbound])
}

// IgnoreRow ignores one new message with the reason and the rule that decided it. False means that
// it is not new any more.
func IgnoreRow(ctx context.Context, db DB, id int64, reason string, ruleID *int64) (bool, error) {
	tag, err := db.Exec(ctx, "UPDATE inbound SET status = 'ignored', reason = $2, rule_id = $3 WHERE id = $1 AND status = 'new'", id, reason, ruleID)
	return tag.RowsAffected() == 1, err
}

// RunRows returns the messages that an open run works on, oldest first.
func RunRows(ctx context.Context, db DB, runID int64) ([]Inbound, error) {
	rows, err := db.Query(ctx, "SELECT * FROM inbound WHERE run_id = $1 AND status = 'in-progress' ORDER BY id", runID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByName[Inbound])
}

// IgnoreNew ignores the new messages of a room and returns how many there were.
func IgnoreNew(ctx context.Context, db DB, roomID, reason string) (int, error) {
	tag, err := db.Exec(ctx, "UPDATE inbound SET status = 'ignored', reason = $2 WHERE room_id = $1 AND status = 'new'", roomID, reason)
	return int(tag.RowsAffected()), err
}

// FinishRunRows ends the messages of a run as handled or failed.
func FinishRunRows(ctx context.Context, db DB, runID int64, status, reason string) error {
	if status != "handled" && status != "failed" {
		return errors.New("inbound: the message of a run ends as handled or failed")
	}
	_, err := db.Exec(ctx, "UPDATE inbound SET status = $2, reason = $3 WHERE run_id = $1 AND status = 'in-progress'", runID, status, nilIfEmpty(reason))
	return err
}

// RequeueRunRows makes the messages of a run new again and returns how many there were.
func RequeueRunRows(ctx context.Context, db DB, runID int64) (int, error) {
	tag, err := db.Exec(ctx, "UPDATE inbound SET status = 'new', run_id = NULL WHERE run_id = $1 AND status = 'in-progress'", runID)
	return int(tag.RowsAffected()), err
}

// SetMediaOutcome notes on a message of an open run whether the agent can fetch its file: attached
// with an empty reason, else not_attached. False means that the message is not the run's.
func SetMediaOutcome(ctx context.Context, db DB, id, runID int64, reason string) (bool, error) {
	status := "attached"
	if reason != "" {
		status = "not_attached"
	}
	tag, err := db.Exec(ctx, "UPDATE inbound SET media_status = $3, media_reason = $4 WHERE id = $1 AND run_id = $2 AND status = 'in-progress'",
		id, runID, status, nilIfEmpty(reason))
	return tag.RowsAffected() == 1, err
}

// TurnEnded tells whether the turn that calls a tool of the session in the room has ended other
// than completed, and how: a tool call that kagent still runs for such a turn may not send or
// upload for it (R48). The tool call carries the session but not the task, so the run is found
// from the two newest runs of the session in the room: the newest run when it failed, and the run
// before it when the newest is starting and has no task yet (only a leftover task of the earlier
// run can call then, until the new run cancels it). A session without a run in the room, or
// whose calling run is open or done, has not ended.
func TurnEnded(ctx context.Context, db DB, session uuid.UUID, roomID string) (reason string, ended bool, err error) {
	rows, err := db.Query(ctx, "SELECT * FROM runs WHERE session_id = $1 AND room_id = $2 ORDER BY id DESC LIMIT 2", session, roomID)
	if err != nil {
		return "", false, err
	}
	runs, err := pgx.CollectRows(rows, pgx.RowToStructByName[Run])
	if err != nil || len(runs) == 0 {
		return "", false, err
	}
	run := runs[0]
	if run.Status == "starting" && run.TaskID == nil && len(runs) == 2 {
		run = runs[1]
	}
	if run.Status != "failed" {
		return "", false, nil
	}
	if run.Reason == nil {
		return "failed", true, nil
	}
	return *run.Reason, true, nil
}
