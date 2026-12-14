package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// ErrNoReservation says that the run holds no active reservation that the session could fill.
var ErrNoReservation = errors.New("no active reservation for this run")

// ActiveBindingForRoom returns the binding or reservation of the room, nil without one.
func ActiveBindingForRoom(ctx context.Context, db DB, roomID string) (*Binding, error) {
	return maybe[Binding](ctx, db, "SELECT * FROM bindings WHERE room_id = $1 AND released_at IS NULL", roomID)
}

// ActiveBindingForSession returns the binding of the session, nil without one.
func ActiveBindingForSession(ctx context.Context, db DB, id uuid.UUID) (*Binding, error) {
	return maybe[Binding](ctx, db, "SELECT * FROM bindings WHERE session_id = $1 AND released_at IS NULL", id)
}

// ReserveBinding keeps an unbound room for the session that the run will create. It returns
// false when the room is bound or reserved already.
func ReserveBinding(ctx context.Context, tx pgx.Tx, roomID string, runID int64) (bool, error) {
	tag, err := tx.Exec(ctx, `
		INSERT INTO bindings (room_id, origin, run_id) VALUES ($1, 'inbound', $2)
		ON CONFLICT (room_id) WHERE released_at IS NULL DO NOTHING`, roomID, runID)
	return tag.RowsAffected() == 1, err
}

// FillBinding turns the reservation of the run into a binding to the session. The same call may
// be repeated. ErrNoReservation when the reservation is gone or has another session.
func FillBinding(ctx context.Context, tx pgx.Tx, runID int64, session uuid.UUID, agent string) error {
	tag, err := tx.Exec(ctx, `
		UPDATE bindings SET session_id = $2, agent = $3
		WHERE run_id = $1 AND released_at IS NULL AND (session_id IS NULL OR session_id = $2)`, runID, session, agent)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNoReservation
	}
	return err
}

// BindForSend binds an agent's session to the room of its first send. The refusal is
// room_bound or session_bound, or empty when the two are bound to each other afterwards.
func BindForSend(ctx context.Context, tx pgx.Tx, roomID string, session uuid.UUID, agent string, sendID int64) (refusal string, err error) {
	b, err := ActiveBindingForRoom(ctx, tx, roomID)
	if err != nil {
		return "", err
	}
	if b != nil {
		if b.SessionID != nil && *b.SessionID == session {
			return "", nil
		}
		return "room_bound", nil
	}
	// The indexes decide, so a binding made since the check also refuses. The savepoint keeps
	// the transaction usable.
	err = pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error {
		_, err := sp.Exec(ctx, "INSERT INTO bindings (room_id, session_id, agent, origin, send_id) VALUES ($1, $2, $3, 'agent', $4)",
			roomID, session, agent, sendID)
		return err
	})
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		switch pg.ConstraintName {
		case "bindings_active_room_idx":
			return "room_bound", nil
		case "bindings_active_session_idx":
			return "session_bound", nil
		}
	}
	if err != nil {
		return "", fmt.Errorf("bind room: %w", err)
	}
	return "", nil
}

// ReleaseBinding ends a binding or reservation. A released one keeps its first reason.
func ReleaseBinding(ctx context.Context, db DB, id int64, reason string) error {
	_, err := db.Exec(ctx, "UPDATE bindings SET released_at = now(), release_reason = $2 WHERE id = $1 AND released_at IS NULL", id, reason)
	return err
}
