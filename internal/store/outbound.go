package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// NewOutbound is one message for a room, split into chunks of text followed by files. Its kind
// decides which ids it needs; they give the rows their fixed transaction ids:
//
//	error            RunID                               kmc-r<run>-error-<n>
//	question         RunID, QuestionID, QuestionIndex    kmc-q<question>-<index>-<n>
//	agent, reaction  SendID                              kmc-s<send>-<n>
//	notice           RequestID                           kmc-d<request>-<n>
//	notice           AlertID                             kmc-a<alert>-<n>
type NewOutbound struct {
	RoomID        string
	Kind          string
	EventType     string // empty means m.room.message
	RunID         int64
	SendID        int64
	QuestionID    int64
	QuestionIndex int
	RequestID     int64
	AlertID       int64 // a notice of an alert, instead of RequestID
	FirstN        int   // the n of the first row, above 0 for a later message of the same request
	Chunks        []string
	Files         []SendFile      // only for kind agent; each row points to its file by Position
	RelatesTo     json.RawMessage // the m.relates_to of the first row
}

// txnPrefix checks the ids and the size of o and returns its transaction ids without the n.
func (o NewOutbound) txnPrefix() (string, error) {
	has := func(run, send, question, request bool) bool {
		return run == (o.RunID > 0) && send == (o.SendID > 0) && question == (o.QuestionID > 0) && request == (o.RequestID > 0) && o.AlertID == 0
	}
	var prefix string
	var ids, size bool
	one := len(o.Chunks) == 1 && len(o.Files) == 0
	texts := len(o.Chunks) > 0 && len(o.Files) == 0
	switch o.Kind {
	case "error":
		prefix, ids, size = fmt.Sprintf("kmc-r%d-error-", o.RunID), has(true, false, false, false), one
	case "question":
		prefix, ids, size = fmt.Sprintf("kmc-q%d-%d-", o.QuestionID, o.QuestionIndex), has(true, false, true, false), texts
	case "agent":
		prefix, ids, size = fmt.Sprintf("kmc-s%d-", o.SendID), has(false, true, false, false), texts || len(o.Files) > 0
	case "reaction":
		prefix, ids, size = fmt.Sprintf("kmc-s%d-", o.SendID), has(false, true, false, false), one
	case "notice":
		prefix, ids, size = fmt.Sprintf("kmc-d%d-", o.RequestID), has(false, false, false, true), texts
		if o.AlertID > 0 {
			prefix = fmt.Sprintf("kmc-a%d-", o.AlertID)
			ids = o.RunID == 0 && o.SendID == 0 && o.QuestionID == 0 && o.RequestID == 0
		}
	default:
		return "", errors.New("outbound: unknown kind")
	}
	if !ids || !size {
		return "", fmt.Errorf("outbound: wrong ids or number of rows for kind %s", o.Kind)
	}
	return prefix, nil
}

// AddOutbound queues one row per chunk and one per file, in that order, and returns their ids.
// The body of a file row is the file's name. A second call for the same message fails on the
// unique index of txn_id, adds nothing and aborts the transaction: check first or use a savepoint.
func AddOutbound(ctx context.Context, tx pgx.Tx, o NewOutbound) ([]int64, error) {
	prefix, err := o.txnPrefix()
	if err != nil {
		return nil, err
	}
	eventType := o.EventType
	if eventType == "" {
		eventType = "m.room.message"
	}
	bodies := append([]string{}, o.Chunks...)
	positions := make([]*int, len(o.Chunks), len(o.Chunks)+len(o.Files))
	for _, f := range o.Files {
		bodies = append(bodies, f.Name)
		positions = append(positions, &f.Position)
	}
	rows, err := tx.Query(ctx, `
		INSERT INTO outbound (room_id, run_id, send_id, kind, event_type, body, relates_to, file_position, txn_id, status)
		SELECT $1, nullif($2::bigint, 0), nullif($3::bigint, 0), $4, $5, body, CASE WHEN n = 1 THEN $6::jsonb END, position,
		       $7::text || (n - 1 + $8::int), 'pending'
		FROM unnest($9::text[], $10::smallint[]) WITH ORDINALITY AS r (body, position, n)
		ORDER BY n
		RETURNING id`,
		o.RoomID, o.RunID, o.SendID, o.Kind, eventType, o.RelatesTo, prefix, o.FirstN, bodies, positions)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[int64])
}
