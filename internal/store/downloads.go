package store

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// NewDownload is a file that an agent may fetch once from an address. Only the SHA-256 of the
// token is stored. SHA256 is hex.
type NewDownload struct {
	TokenSHA256 []byte
	SessionID   uuid.UUID
	RoomID      string
	Name, Mime  string
	Size        int64
	SHA256      string
	Data        []byte
	ExpiresAt   time.Time
}

// InsertDownload stores an open download.
func InsertDownload(ctx context.Context, db DB, d NewDownload) error {
	_, err := db.Exec(ctx, `
		INSERT INTO downloads (token_sha256, session_id, room_id, name, mime, size, sha256, data, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		d.TokenSHA256, d.SessionID, d.RoomID, d.Name, d.Mime, d.Size, d.SHA256, d.Data, d.ExpiresAt)
	return err
}

// TakeDownload gives the file of this token hash to the session it was made for, once: the row
// and its bytes are deleted by the same statement. Nil when there is none, it is used or expired,
// or it belongs to another session (which leaves it as it was).
func TakeDownload(ctx context.Context, db DB, tokenSHA256 []byte, session uuid.UUID, now time.Time) (*Download, error) {
	var d Download
	err := db.QueryRow(ctx, `
		DELETE FROM downloads WHERE token_sha256 = $1 AND session_id = $2 AND status = 'open' AND expires_at > $3
		RETURNING id, session_id, room_id, name, mime, size, sha256, data, status, created_at, expires_at`,
		tokenSHA256, session, now).Scan(&d.ID, &d.SessionID, &d.RoomID, &d.Name, &d.Mime, &d.Size, &d.SHA256, &d.Data, &d.Status, &d.CreatedAt, &d.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &d, nil
}

// DeleteExpiredDownloads removes downloads, with their bytes, that expired before now.
func DeleteExpiredDownloads(ctx context.Context, db DB, now time.Time) (int64, error) {
	tag, err := db.Exec(ctx, "DELETE FROM downloads WHERE expires_at <= $1", now)
	return tag.RowsAffected(), err
}

// InsertAttachmentFetch records that the session fetched the attachment of a message at at.
func InsertAttachmentFetch(ctx context.Context, db DB, roomID string, inboundID int64, session uuid.UUID, at time.Time) error {
	_, err := db.Exec(ctx, "INSERT INTO attachment_fetches (room_id, inbound_id, session_id, created_at) VALUES ($1, $2, $3, $4)",
		roomID, inboundID, session, at)
	return err
}

// CountAttachmentFetches counts the fetches in the room since a time, by any session.
func CountAttachmentFetches(ctx context.Context, db DB, roomID string, since time.Time) (int, error) {
	var n int
	err := db.QueryRow(ctx, "SELECT count(*) FROM attachment_fetches WHERE room_id = $1 AND created_at >= $2", roomID, since).Scan(&n)
	return n, err
}
