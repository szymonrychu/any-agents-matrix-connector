package store

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Alert is a message that any-agents posted into the owner's room over the API. State is Queued,
// Sent or Failed and comes from its outbound row.
type Alert struct {
	ID         int64
	Key        string
	Digest     string
	Link       string
	OutboundID int64
	CreatedAt  time.Time
	State      string
}

// NewAlert is an alert to store: the key and the digest of the call, and what the row says.
type NewAlert struct {
	Key, Digest, Link, Room, Text string
}

// AlertBody is what the row says: the text for the owner and the link.
func AlertBody(text, link string) string { return text + "\n" + link }

// AlertWords are the only words of an alert that agents read in the history of a room.
const AlertWords = "Alert from any-agents"

const alertSelect = `
	SELECT a.id, a.idem_key, a.body_digest, a.link, COALESCE(a.outbound_id, 0), a.created_at,
	       CASE o.status WHEN 'sent' THEN 'Sent' WHEN 'failed' THEN 'Failed' ELSE 'Queued' END
	FROM alerts a LEFT JOIN outbound o ON o.id = a.outbound_id`

// AlertByKey returns the alert of the key, nil when there is none.
func AlertByKey(ctx context.Context, db DB, key string) (*Alert, error) {
	var a Alert
	err := db.QueryRow(ctx, alertSelect+" WHERE a.idem_key = $1", key).Scan(&a.ID, &a.Key, &a.Digest, &a.Link, &a.OutboundID, &a.CreatedAt, &a.State)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &a, err
}

// CountAlertsSince counts the alerts made since the time.
func CountAlertsSince(ctx context.Context, db DB, since time.Time) (int, error) {
	var n int
	err := db.QueryRow(ctx, "SELECT count(*) FROM alerts WHERE created_at > $1", since).Scan(&n)
	return n, err
}

// AddAlert stores the alert and its outbound row of kind notice in the transaction. A key that
// exists fails on its unique index. The caller holds a lock that serializes the check of the key
// and of the limit with this insert.
func AddAlert(ctx context.Context, tx pgx.Tx, n NewAlert) (Alert, error) {
	var id int64
	if err := tx.QueryRow(ctx, "INSERT INTO alerts (idem_key, body_digest, link) VALUES ($1, $2, $3) RETURNING id", n.Key, n.Digest, n.Link).Scan(&id); err != nil {
		return Alert{}, err
	}
	ids, err := AddOutbound(ctx, tx, NewOutbound{RoomID: n.Room, Kind: "notice", AlertID: id, Chunks: []string{AlertBody(n.Text, n.Link)}})
	if err != nil {
		return Alert{}, err
	}
	if _, err := tx.Exec(ctx, "UPDATE alerts SET outbound_id = $2 WHERE id = $1", id, ids[0]); err != nil {
		return Alert{}, err
	}
	a, err := AlertByKey(ctx, tx, n.Key)
	if err != nil || a == nil {
		return Alert{}, errors.Join(err, errors.New("alert: stored row not found"))
	}
	return *a, nil
}

// RoomsServedBy returns the rooms the sessions serve or have served (bindings, runs, sends).
func RoomsServedBy(ctx context.Context, db DB, sessions []uuid.UUID) ([]string, error) {
	if len(sessions) == 0 {
		return nil, nil
	}
	rows, err := db.Query(ctx, `
		SELECT room_id FROM bindings WHERE session_id = ANY($1)
		UNION SELECT room_id FROM runs WHERE session_id = ANY($1)
		UNION SELECT room_id FROM sends WHERE session_id = ANY($1) AND status <> 'refused'
		ORDER BY 1`, sessions)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// RoomRequestedBy tells whether a request about the room was made by one of the sessions or by the
// agent. A request without a session or an agent (the accept that the page queues) was made by
// nobody and does not count.
func RoomRequestedBy(ctx context.Context, db DB, roomID string, sessions []uuid.UUID, agent string) (bool, error) {
	var found bool
	err := db.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM room_requests WHERE room_id = $1
		                 AND (session_id = ANY($2) OR ($3 <> '' AND agent = $3)))`, roomID, sessions, agent).Scan(&found)
	return found, err
}
