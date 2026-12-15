package store

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// NewUpload is a one-time address for a file an agent puts. Only the SHA-256 of the token is stored.
type NewUpload struct {
	TokenSHA256 []byte
	SessionID   uuid.UUID
	RoomID      string
	Name        string
	Size        int64 // what the agent said it will put; reserved until the file arrives
	ExpiresAt   time.Time
}

// InsertUpload stores an open upload and returns its id.
func InsertUpload(ctx context.Context, db DB, u NewUpload) (uuid.UUID, error) {
	var id uuid.UUID
	err := db.QueryRow(ctx, `
		INSERT INTO uploads (token_sha256, session_id, room_id, name, size, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6) RETURNING id`,
		u.TokenSHA256, u.SessionID, u.RoomID, u.Name, u.Size, u.ExpiresAt).Scan(&id)
	return id, err
}

// OpenUploadByToken returns the upload that this token hash made, while it is open and not
// expired; nil otherwise. The bytes are not read; Size is the declared size.
func OpenUploadByToken(ctx context.Context, db DB, tokenSHA256 []byte, now time.Time) (*Upload, error) {
	var u Upload
	err := db.QueryRow(ctx, `
		SELECT id, token_sha256, session_id, room_id, name, status, size, created_at, expires_at
		FROM uploads WHERE token_sha256 = $1 AND status = 'open' AND expires_at > $2`,
		tokenSHA256, now).Scan(&u.ID, &u.TokenSHA256, &u.SessionID, &u.RoomID, &u.Name, &u.Status, &u.Size, &u.CreatedAt, &u.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

// StoredUpload is what arrived at an upload address, after cleaning.
type StoredUpload struct {
	Mime   string
	Size   int64
	SHA256 string // hex
	W, H   int
	Data   []byte
}

// StoreUpload moves an open, unexpired upload to stored with its bytes. False when the address
// was used or expired meanwhile: an address takes one file.
func StoreUpload(ctx context.Context, db DB, id uuid.UUID, now time.Time, s StoredUpload) (bool, error) {
	tag, err := db.Exec(ctx, `
		UPDATE uploads SET status = 'stored', mime = $3, size = $4, sha256 = $5, w = $6, h = $7, data = $8
		WHERE id = $1 AND status = 'open' AND expires_at > $2`,
		id, now, s.Mime, s.Size, s.SHA256, nilIfZero(s.W), nilIfZero(s.H), s.Data)
	return tag.RowsAffected() == 1, err
}

// DeleteExpiredUploads removes uploads, with their bytes, that expired before now.
func DeleteExpiredUploads(ctx context.Context, db DB, now time.Time) (int64, error) {
	tag, err := db.Exec(ctx, "DELETE FROM uploads WHERE expires_at <= $1", now)
	return tag.RowsAffected(), err
}

// ClaimableUpload is a stored upload of a session in a room, without its bytes.
type ClaimableUpload struct {
	ID         uuid.UUID
	Name, Mime string
	Size       int64
}

// LockStoredUploads reads the stored, unexpired uploads with these ids that belong to the session
// and the room, and locks them. Ids that do not qualify are missing from the result.
func LockStoredUploads(ctx context.Context, tx pgx.Tx, session uuid.UUID, roomID string, ids []uuid.UUID, now time.Time) (map[uuid.UUID]ClaimableUpload, error) {
	rows, err := tx.Query(ctx, `
		SELECT id, name, mime, size FROM uploads
		WHERE id = ANY($1) AND session_id = $2 AND room_id = $3 AND status = 'stored' AND expires_at > $4
		FOR UPDATE`, ids, session, roomID, now)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[ClaimableUpload])
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID]ClaimableUpload, len(list))
	for _, u := range list {
		out[u.ID] = u
	}
	return out, nil
}

// MoveUploadToSend copies the stored upload into send_files as the file at position of the send
// and deletes the upload, so the address and its bytes are gone before the send.
func MoveUploadToSend(ctx context.Context, tx pgx.Tx, sendID int64, position int, uploadID uuid.UUID, msgtype string) (SendFile, error) {
	f := SendFile{SendID: sendID, Position: position, UploadID: uploadID, Msgtype: msgtype}
	err := tx.QueryRow(ctx, `
		INSERT INTO send_files (send_id, position, upload_id, name, mime, msgtype, size, sha256, w, h, data)
		SELECT $1, $2, id, name, mime, $3, size, sha256, w, h, data FROM uploads WHERE id = $4
		RETURNING name, mime, size, sha256, w, h`,
		sendID, position, msgtype, uploadID).Scan(&f.Name, &f.Mime, &f.Size, &f.SHA256, &f.W, &f.H)
	if err != nil {
		return SendFile{}, err
	}
	_, err = tx.Exec(ctx, "DELETE FROM uploads WHERE id = $1", uploadID)
	return f, err
}

// PendingUploads is what a session and its room hold in uploads that are not claimed or expired:
// open ones with their declared size, stored ones with their real size.
type PendingUploads struct {
	SessionCount, RoomCount int
	SessionBytes, RoomBytes int64
}

// PendingUploadsOf counts the unexpired uploads of the room, and of the session within it.
func PendingUploadsOf(ctx context.Context, db DB, session uuid.UUID, roomID string, now time.Time) (PendingUploads, error) {
	var p PendingUploads
	err := db.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE session_id = $1)::int, count(*)::int,
		       COALESCE(sum(size) FILTER (WHERE session_id = $1), 0)::bigint, COALESCE(sum(size), 0)::bigint
		FROM uploads WHERE room_id = $2 AND status IN ('open', 'stored') AND expires_at > $3`,
		session, roomID, now).Scan(&p.SessionCount, &p.RoomCount, &p.SessionBytes, &p.RoomBytes)
	return p, err
}
