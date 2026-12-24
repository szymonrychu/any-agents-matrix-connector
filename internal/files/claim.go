package files

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

// msgtype is the Matrix message type of a file from its mime type, as media.PrepareOutbound gives
// it: HEIC is not shown as a picture, so it goes as a file.
func msgtype(mime string) string {
	switch {
	case mime == "image/heic":
		return "m.file"
	case strings.HasPrefix(mime, "image/"):
		return "m.image"
	case strings.HasPrefix(mime, "video/"):
		return "m.video"
	case strings.HasPrefix(mime, "audio/"):
		return "m.audio"
	}
	return "m.file"
}

// Claim turns the uploads of the caller into the files of a send, in the order of ids: each file
// is stored with the send (its bytes included) and its upload and address are deleted in the
// same transaction. Anything the caller may not send is a *contract.ToolError: files_not_allowed,
// invalid_request (more than MATRIX_AGENT_FILES_PER_SEND), file_not_found (unknown, used,
// expired, of another session or another room, or named twice) and room_file_bytes_limit. The
// caller holds LockSession; the send exists.
func (f *Files) Claim(ctx context.Context, tx pgx.Tx, snap *settings.Snapshot, c contract.Caller, roomID string, sendID int64, ids []uuid.UUID) ([]store.SendFile, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	limits := snap.Limits().Agent
	if !snap.Room(roomID).AgentsMaySendFiles {
		return nil, refused("files_not_allowed", "this room does not accept files from agents (agents_may_send_files)", nil)
	}
	if len(ids) > limits.FilesPerSend {
		return nil, refused("invalid_request", "file_ids: too many files in one message", map[string]any{"max_files": limits.FilesPerSend})
	}
	if err := store.LockRoom(ctx, tx, roomID); err != nil {
		return nil, err
	}
	now := f.now()
	found, err := store.LockStoredUploads(ctx, tx, c.SessionID, roomID, ids, now)
	if err != nil {
		return nil, err
	}
	seen := map[uuid.UUID]bool{}
	var total int64
	for n, id := range ids {
		u, ok := found[id]
		if !ok || seen[id] {
			return nil, refused("file_not_found", "file_ids: no such file of this session; ask chat_upload for a new address and put the file again", map[string]any{"index": n})
		}
		seen[id] = true
		total += u.Size
	}
	used, err := f.roomBytes(ctx, tx, roomID, now)
	if err != nil {
		return nil, err
	}
	if used+total > limits.RoomFileBytesPerHour {
		return nil, refused("room_file_bytes_limit", "room: the file bytes per hour to one room are used up", nil)
	}
	out := make([]store.SendFile, len(ids))
	for n, id := range ids {
		if out[n], err = store.MoveUploadToSend(ctx, tx, sendID, n, id, msgtype(found[id].Mime)); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (f *Files) roomBytes(ctx context.Context, db store.DB, roomID string, now time.Time) (int64, error) {
	return store.RoomFileBytesSince(ctx, db, roomID, now.Add(-roomBytesIn))
}
