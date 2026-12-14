package store

import (
	"context"
	"errors"
	"strings"
	"time"
)

// Reasons of an inbound row that this part of the system sets. Whoever decides about a message
// (policy) sets the others.
const (
	ReasonRedacted           = "redacted"
	ReasonHistory            = "history"
	ReasonUnsupportedContent = "unsupported_content"
	ReasonRoomEncrypted      = "room_encrypted"
	ReasonRoomInfrastructure = "room_infrastructure"
	reasonDeniedPrefix       = "denied"
)

// WithholdsBody says whether a row with this reason keeps neither the text nor the raw event:
// the room may not be read, the sender is denied, or the content is not text or media.
func WithholdsBody(reason string) bool {
	switch reason {
	case ReasonUnsupportedContent, ReasonRoomEncrypted, ReasonRoomInfrastructure, ReasonRedacted:
		return true
	}
	return strings.HasPrefix(reason, reasonDeniedPrefix)
}

// NewInbound is one message to store. Status is new or ignored; an empty Reason means none.
// A row that withholds its body (see WithholdsBody) or is Redacted gets no body, no media and no
// raw event. Source is sync or history; a history row is always ignored.
type NewInbound struct {
	Message
	Mentioned bool
	Status    string
	Reason    string
	RuleID    *int64
	Source    string
	Redacted  bool
}

// InsertInbound stores one message once: false when the event id is known already. The sender's
// display name is the one of the users table.
func InsertInbound(ctx context.Context, db DB, in NewInbound) (bool, error) {
	if in.Source == "" {
		in.Source = "sync"
	}
	if in.Status != "new" && in.Status != "ignored" {
		return false, errors.New("inbound: status of a new row is new or ignored")
	}
	if in.Source == "history" && in.Status != "ignored" {
		return false, errors.New("inbound: a history row is ignored")
	}
	var body *string
	var raw []byte
	var m Media
	if !in.Redacted && !WithholdsBody(in.Reason) {
		body = &in.Body
		raw = in.Raw
		if in.Media != nil {
			m = *in.Media
		}
	}
	var at *time.Time
	if !in.At.IsZero() {
		at = &in.At
	}
	tag, err := db.Exec(ctx, `
		INSERT INTO inbound (event_id, room_id, sender, sender_name, body, mentioned, origin_ts, status, reason, rule_id,
		                     media_kind, media_url, media_mime, media_size, media_name, media_w, media_h,
		                     reply_to_event_id, source, redacted, raw)
		VALUES ($1, $2, $3, (SELECT display_name FROM users WHERE user_id = $3), $4, $5, $6, $7, $8, $9,
		        $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20)
		ON CONFLICT (event_id) DO NOTHING`,
		in.EventID, in.RoomID, in.Sender, body, in.Mentioned, at, in.Status, nilIfEmpty(in.Reason), in.RuleID,
		nilIfEmpty(m.Kind), nilIfEmpty(m.URL), nilIfEmpty(m.Mime), nilIfZero(m.Size), nilIfEmpty(m.Name),
		nilIfZero(m.W), nilIfZero(m.H),
		nilIfEmpty(in.ReplyTo), in.Source, in.Redacted, rawOrNil(raw))
	return tag.RowsAffected() == 1, err
}

func nilIfZero[T int | int64](v T) *T {
	if v == 0 {
		return nil
	}
	return &v
}

func rawOrNil(raw []byte) any {
	if len(raw) == 0 {
		return nil
	}
	return raw
}

// StoreHistoryEvent stores an event of the room's history as an ignored row of source history,
// with the reason that says why it is not an order (the policy's refusal, or ReasonHistory). A
// reason that withholds the body keeps neither text nor raw event. The row is new only once:
// false means the event was known.
func StoreHistoryEvent(ctx context.Context, db DB, m Message, reason string) (bool, error) {
	return InsertInbound(ctx, db, NewInbound{
		Message:  m,
		Status:   "ignored",
		Reason:   reason,
		Source:   "history",
		Redacted: reason == ReasonRedacted,
	})
}

// ApplyEdit folds an edit into the original row: only the original sender's, only a row that
// still has a body (a withheld or redacted row stays as it is), and only an edit newer than the last.
func ApplyEdit(ctx context.Context, db DB, roomID, eventID, sender, body string, at time.Time) (bool, error) {
	tag, err := db.Exec(ctx, `
		UPDATE inbound SET body = $1, edited_at = $2
		WHERE room_id = $3 AND event_id = $4 AND sender = $5 AND NOT redacted
		  AND body IS NOT NULL AND (edited_at IS NULL OR edited_at < $2)`,
		body, at, roomID, eventID, sender)
	return tag.RowsAffected() == 1, err
}

// ApplyRedaction blanks the row's text, raw event and media and marks it redacted. A row that
// still waits is ignored, so it never reaches an agent. True when the row was newly redacted.
func ApplyRedaction(ctx context.Context, db DB, roomID, eventID string) (bool, error) {
	tag, err := db.Exec(ctx, `
		UPDATE inbound SET redacted = true, body = NULL, raw = NULL, media_kind = NULL, media_url = NULL,
			media_name = NULL, media_mime = NULL, media_size = NULL, media_w = NULL, media_h = NULL
		WHERE room_id = $1 AND event_id = $2 AND NOT redacted`, roomID, eventID)
	if err != nil {
		return false, err
	}
	changed := tag.RowsAffected() == 1
	_, err = db.Exec(ctx, "UPDATE inbound SET status = 'ignored', reason = $3 WHERE room_id = $1 AND event_id = $2 AND status = 'new'",
		roomID, eventID, ReasonRedacted)
	return changed, err
}

const eventTime = "COALESCE(origin_ts, received_at)"

// OldestSyncEventID returns the event id of the room's oldest row of source sync, empty without
// one. It is where the history crawl of a room stops.
func OldestSyncEventID(ctx context.Context, db DB, roomID string) (string, error) {
	rows, err := db.Query(ctx, "SELECT event_id FROM inbound WHERE room_id = $1 AND source = 'sync' ORDER BY "+eventTime+", id LIMIT 1", roomID)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var id string
	if rows.Next() {
		if err := rows.Scan(&id); err != nil {
			return "", err
		}
	}
	return id, rows.Err()
}

// CountNew returns the number of rows of the room that wait for a turn.
func CountNew(ctx context.Context, db DB, roomID string) (int, error) {
	var n int
	err := db.QueryRow(ctx, "SELECT count(*) FROM inbound WHERE room_id = $1 AND status = 'new'", roomID).Scan(&n)
	return n, err
}

// PromoteMedia accepts the sender's media rows that were ignored as not_mentioned within window
// of an accepted mention at the given time: the newest first, at most limit rows (the room left
// in the queue). The count of rows moved to new.
func PromoteMedia(ctx context.Context, db DB, roomID, sender string, mention time.Time, window time.Duration, limit int) (int, error) {
	if limit <= 0 {
		return 0, nil
	}
	tag, err := db.Exec(ctx, `
		UPDATE inbound SET status = 'new', reason = NULL
		WHERE id IN (
			SELECT id FROM inbound
			WHERE room_id = $1 AND sender = $2 AND status = 'ignored' AND reason = 'not_mentioned'
			  AND media_kind IS NOT NULL AND `+eventTime+` BETWEEN $3 AND $4
			ORDER BY `+eventTime+` DESC, id DESC LIMIT $5)
		  AND status = 'ignored' AND reason = 'not_mentioned'`,
		roomID, sender, mention.Add(-window), mention.Add(window), limit)
	return int(tag.RowsAffected()), err
}

// RecentAcceptedMention says whether the sender has a mention in the room that was not ignored,
// within window before the given time.
func RecentAcceptedMention(ctx context.Context, db DB, roomID, sender string, when time.Time, window time.Duration) (bool, error) {
	var found bool
	err := db.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM inbound
		               WHERE room_id = $1 AND sender = $2 AND mentioned AND status <> 'ignored'
		                 AND `+eventTime+` BETWEEN $3 AND $4)`,
		roomID, sender, when.Add(-window), when).Scan(&found)
	return found, err
}
