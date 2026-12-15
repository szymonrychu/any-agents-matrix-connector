package store

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// NewSend is one message or reaction of an agent. Status is always queued.
type NewSend struct {
	SessionID  uuid.UUID
	Agent      string
	Kind       string // message or reaction
	RoomID     string
	Text, Key  *string
	ReplyTo    *string // the reference as the agent wrote it: m<n> or s<n>
	RefEventID *string
}

// InsertSend stores the send and returns its id.
func InsertSend(ctx context.Context, db DB, s NewSend) (int64, error) {
	var id int64
	err := db.QueryRow(ctx, `
		INSERT INTO sends (session_id, agent, kind, room_id, text, key, reply_to, ref_event_id, status)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'queued') RETURNING id`,
		s.SessionID, s.Agent, s.Kind, s.RoomID, s.Text, s.Key, s.ReplyTo, s.RefEventID).Scan(&id)
	return id, err
}

// SendByID returns the send, nil when there is none.
func SendByID(ctx context.Context, db DB, id int64) (*Send, error) {
	return maybe[Send](ctx, db, "SELECT * FROM sends WHERE id = $1", id)
}

// RecentSends counts the session's sends of any status and kind from the last seconds.
func RecentSends(ctx context.Context, db DB, session uuid.UUID, seconds int) (int, error) {
	var n int
	err := db.QueryRow(ctx, "SELECT count(*) FROM sends WHERE session_id = $1 AND created_at > now() - make_interval(secs => $2)",
		session, seconds).Scan(&n)
	return n, err
}

// DuplicateSend returns the newest queued, sending or sent send of the session from the last
// seconds with the same room, kind, text and key, and with files of the same SHA-256 in the same
// order (none for a send without files). A reply target counts only for a reaction, where it is
// the target. The send with the id except is not looked at.
func DuplicateSend(ctx context.Context, db DB, s NewSend, seconds int, fileHashes []string, except int64) (*Send, error) {
	if fileHashes == nil {
		fileHashes = []string{}
	}
	return maybe[Send](ctx, db, `
		SELECT * FROM sends
		WHERE session_id = $1 AND room_id = $2 AND kind = $3
		  AND text IS NOT DISTINCT FROM $4::text AND key IS NOT DISTINCT FROM $5::text
		  AND (kind = 'message' OR reply_to IS NOT DISTINCT FROM $6::text)
		  AND COALESCE((SELECT array_agg(f.sha256 ORDER BY f.position) FROM send_files f WHERE f.send_id = sends.id), '{}') = $8::text[]
		  AND id <> $9
		  AND status IN ('queued', 'sending', 'sent')
		  AND created_at > now() - make_interval(secs => $7)
		ORDER BY id DESC LIMIT 1`,
		s.SessionID, s.RoomID, s.Kind, s.Text, s.Key, s.ReplyTo, seconds, fileHashes, except)
}

// DuplicateSendOfUploads is DuplicateSend for a message that names uploads: the newest send of
// the session from the last seconds that was made of the same uploads in the same order, with
// the same room and text. The uploads are used up by then, so they are known by their ids only.
func DuplicateSendOfUploads(ctx context.Context, db DB, s NewSend, seconds int, uploads []uuid.UUID) (*Send, error) {
	return maybe[Send](ctx, db, `
		SELECT * FROM sends
		WHERE session_id = $1 AND room_id = $2 AND kind = 'message' AND text IS NOT DISTINCT FROM $3::text
		  AND (SELECT array_agg(f.upload_id ORDER BY f.position) FROM send_files f WHERE f.send_id = sends.id) = $4::uuid[]
		  AND status IN ('queued', 'sending', 'sent')
		  AND created_at > now() - make_interval(secs => $5)
		ORDER BY id DESC LIMIT 1`,
		s.SessionID, s.RoomID, s.Text, uploads, seconds)
}

// SendSize is what the hourly chunk cap of a room needs to know about one send.
type SendSize struct {
	Kind  string
	Text  *string
	Files int
}

// RoomSendSizes lists the sends to the room from the last seconds that were not refused, by any
// session.
func RoomSendSizes(ctx context.Context, db DB, roomID string, seconds int) ([]SendSize, error) {
	rows, err := db.Query(ctx, `
		SELECT kind, text, (SELECT count(*) FROM send_files f WHERE f.send_id = sends.id)::int
		FROM sends
		WHERE room_id = $1 AND status <> 'refused' AND created_at > now() - make_interval(secs => $2)`, roomID, seconds)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (SendSize, error) {
		var s SendSize
		return s, r.Scan(&s.Kind, &s.Text, &s.Files)
	})
}

// PendingOutbound returns up to limit pending rows, oldest first.
func PendingOutbound(ctx context.Context, db DB, limit int) ([]Outbound, error) {
	rows, err := db.Query(ctx, "SELECT * FROM outbound WHERE status = 'pending' ORDER BY id LIMIT $1", limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByName[Outbound])
}

// MarkOutboundTried notes the time of the first try of a row, once. The sync reads it as "an
// own post may be on its way", so it is written before the call that posts.
func MarkOutboundTried(ctx context.Context, db DB, id int64) error {
	_, err := db.Exec(ctx, "UPDATE outbound SET first_try_at = COALESCE(first_try_at, now()) WHERE id = $1 AND status = 'pending'", id)
	return err
}

// MarkOutboundSent ends a pending row as sent. It returns false when the row was not pending.
func MarkOutboundSent(ctx context.Context, db DB, id int64, eventID string) (bool, error) {
	tag, err := db.Exec(ctx, "UPDATE outbound SET status = 'sent', event_id = $2, sent_at = now() WHERE id = $1 AND status = 'pending'", id, eventID)
	return tag.RowsAffected() == 1, err
}

// MarkOutboundFailed ends a pending row as failed. It returns false when the row was not pending.
func MarkOutboundFailed(ctx context.Context, db DB, id int64, reason string) (bool, error) {
	tag, err := db.Exec(ctx, "UPDATE outbound SET status = 'failed', reason = $2 WHERE id = $1 AND status = 'pending'", id, reason)
	return tag.RowsAffected() == 1, err
}

// FailPendingOfSend fails every pending row of the send and returns how many there were.
func FailPendingOfSend(ctx context.Context, db DB, sendID int64, reason string) (int, error) {
	tag, err := db.Exec(ctx, "UPDATE outbound SET status = 'failed', reason = $2 WHERE send_id = $1 AND status = 'pending'", sendID, reason)
	return int(tag.RowsAffected()), err
}

// OutboundEventTaken says that a row has the event id already.
func OutboundEventTaken(ctx context.Context, db DB, eventID string) (bool, error) {
	var taken bool
	err := db.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM outbound WHERE event_id = $1)", eventID).Scan(&taken)
	return taken, err
}

// SettleSends gives every queued send whose rows have all ended its end: sent with the event id
// of the first row when all rows were sent, else failed with the reason of the first failed row.
// A send that ends without a sent row gives up the binding it made. It returns how many it ended.
func SettleSends(ctx context.Context, tx pgx.Tx) (int, error) {
	rows, err := tx.Query(ctx, `
		SELECT s.id,
		       count(*) FILTER (WHERE o.status = 'sent') AS sent,
		       count(*) FILTER (WHERE o.status = 'failed') AS failed,
		       (array_agg(o.event_id ORDER BY o.id))[1] AS first_event,
		       (array_agg(o.reason ORDER BY o.id) FILTER (WHERE o.status = 'failed'))[1] AS first_reason
		FROM sends s JOIN outbound o ON o.send_id = s.id
		WHERE s.status = 'queued'
		GROUP BY s.id
		HAVING count(*) FILTER (WHERE o.status = 'pending') = 0
		ORDER BY s.id`)
	if err != nil {
		return 0, err
	}
	type ended struct {
		id, sent, failed      int64
		firstEvent, firstFail *string
	}
	done, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (ended, error) {
		var e ended
		return e, r.Scan(&e.id, &e.sent, &e.failed, &e.firstEvent, &e.firstFail)
	})
	if err != nil {
		return 0, err
	}
	for _, e := range done {
		if e.failed == 0 && e.firstEvent != nil {
			_, err = tx.Exec(ctx, "UPDATE sends SET status = 'sent', event_id = $2, sent_at = now() WHERE id = $1", e.id, *e.firstEvent)
		} else {
			reason := "send_failed"
			if e.firstFail != nil {
				reason = *e.firstFail
			}
			if _, err = tx.Exec(ctx, "UPDATE sends SET status = 'failed', reason = $2 WHERE id = $1", e.id, reason); err == nil && e.sent == 0 {
				err = ReleaseBindingOfSend(ctx, tx, e.id)
			}
		}
		if err != nil {
			return 0, err
		}
	}
	return len(done), nil
}

// RefuseSend fails the pending rows of a send and ends it as refused, with the reason. A send
// that has no sent row gives up the binding it made.
func RefuseSend(ctx context.Context, tx pgx.Tx, sendID int64, reason string) error {
	if _, err := FailPendingOfSend(ctx, tx, sendID, reason); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, "UPDATE sends SET status = 'refused', reason = $2 WHERE id = $1 AND status IN ('queued', 'sending')", sendID, reason)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	var sent bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM outbound WHERE send_id = $1 AND status = 'sent')", sendID).Scan(&sent); err != nil || sent {
		return err
	}
	return ReleaseBindingOfSend(ctx, tx, sendID)
}

// ReleaseBindingOfSend ends the binding that the send made, unless a later send of the same
// session reached the same room: the person there may already have a message to answer, and the
// answer must still go to that session.
func ReleaseBindingOfSend(ctx context.Context, db DB, sendID int64) error {
	_, err := db.Exec(ctx, `
		UPDATE bindings SET released_at = now(), release_reason = 'send_failed'
		WHERE send_id = $1 AND released_at IS NULL
		  AND NOT EXISTS (
		      SELECT 1 FROM sends s
		      JOIN sends later ON later.session_id = s.session_id AND later.room_id = s.room_id AND later.id > s.id
		      JOIN outbound o ON o.send_id = later.id AND o.status = 'sent'
		      WHERE s.id = $1)`, sendID)
	return err
}

// OutboundAged says that the row was first tried more than age before now.
func OutboundAged(row Outbound, now time.Time, age time.Duration) bool {
	return row.FirstTryAt != nil && now.Sub(*row.FirstTryAt) > age
}
