package store

import (
	"context"

	"github.com/google/uuid"
)

// OpenRun returns the run of the room in status starting, running or waiting, nil without one.
func OpenRun(ctx context.Context, db DB, roomID string) (*Run, error) {
	return maybe[Run](ctx, db, "SELECT * FROM runs WHERE room_id = $1 AND status IN ('starting', 'running', 'waiting')", roomID)
}

// NewestRunForSession returns the newest run of the session in the room, nil without one. Its
// Reason is timeout or cancelled when it ended so.
func NewestRunForSession(ctx context.Context, db DB, session uuid.UUID, roomID string) (*Run, error) {
	return maybe[Run](ctx, db, "SELECT * FROM runs WHERE session_id = $1 AND room_id = $2 ORDER BY id DESC LIMIT 1", session, roomID)
}
