package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

const sendFileColumns = "send_id, position, upload_id, name, mime, msgtype, size, sha256, w, h, content_uri"

func scanSendFile(row pgx.Row, withData bool) (SendFile, error) {
	var f SendFile
	dest := []any{&f.SendID, &f.Position, &f.UploadID, &f.Name, &f.Mime, &f.Msgtype, &f.Size, &f.SHA256, &f.W, &f.H, &f.ContentURI}
	if withData {
		dest = append(dest, &f.Data)
	}
	return f, row.Scan(dest...)
}

// InsertSendFiles stores the files of a send, bytes included.
func InsertSendFiles(ctx context.Context, db DB, files []SendFile) error {
	for _, f := range files {
		_, err := db.Exec(ctx, `
			INSERT INTO send_files (send_id, position, upload_id, name, mime, msgtype, size, sha256, w, h, data)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
			f.SendID, f.Position, f.UploadID, f.Name, f.Mime, f.Msgtype, f.Size, f.SHA256, f.W, f.H, f.Data)
		if err != nil {
			return err
		}
	}
	return nil
}

// SendFileAt returns the file at a position of a send with its bytes (nil once cleared); nil
// when there is no such file.
func SendFileAt(ctx context.Context, db DB, sendID int64, position int) (*SendFile, error) {
	f, err := scanSendFile(db.QueryRow(ctx, "SELECT "+sendFileColumns+", data FROM send_files WHERE send_id = $1 AND position = $2", sendID, position), true)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &f, nil
}

// SetSendFileURI records the mxc address a file was uploaded to.
func SetSendFileURI(ctx context.Context, db DB, sendID int64, position int, uri string) error {
	_, err := db.Exec(ctx, "UPDATE send_files SET content_uri = $3 WHERE send_id = $1 AND position = $2", sendID, position, uri)
	return err
}

// SendFilesOf lists the files of a send in order, without their bytes.
func SendFilesOf(ctx context.Context, db DB, sendID int64) ([]SendFile, error) {
	rows, err := db.Query(ctx, "SELECT "+sendFileColumns+" FROM send_files WHERE send_id = $1 ORDER BY position", sendID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SendFile
	for rows.Next() {
		f, err := scanSendFile(rows, false)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// SendFileDeliveries returns the status of each file's outbound row by position; a file that is
// not placed yet is absent.
func SendFileDeliveries(ctx context.Context, db DB, sendID int64) (map[int]string, error) {
	rows, err := db.Query(ctx, "SELECT file_position, status FROM outbound WHERE send_id = $1 AND file_position IS NOT NULL", sendID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int]string{}
	for rows.Next() {
		var position int
		var status string
		if err := rows.Scan(&position, &status); err != nil {
			return nil, err
		}
		out[position] = status
	}
	return out, rows.Err()
}

// RoomFileBytesSince returns the file bytes of the room's sends created since a time, by any
// session. A refused send delivered nothing and does not count.
func RoomFileBytesSince(ctx context.Context, db DB, roomID string, since time.Time) (int64, error) {
	var n int64
	err := db.QueryRow(ctx, `
		SELECT COALESCE(sum(f.size), 0)::bigint FROM send_files f JOIN sends s ON s.id = f.send_id
		WHERE s.room_id = $1 AND s.status <> 'refused' AND s.created_at > $2`, roomID, since).Scan(&n)
	return n, err
}

// ClearSettledSendFiles drops the bytes of every file whose send has settled (sent, failed or
// refused) and returns how many files lost them.
func ClearSettledSendFiles(ctx context.Context, db DB) (int64, error) {
	tag, err := db.Exec(ctx, `
		UPDATE send_files SET data = NULL FROM sends
		WHERE sends.id = send_files.send_id AND sends.status IN ('sent', 'failed', 'refused') AND send_files.data IS NOT NULL`)
	return tag.RowsAffected(), err
}
