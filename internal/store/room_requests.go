package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// The states of a room request, in the order they are reached. The owner's decision moves
// pending_confirmation (or candidates) to confirmed or rejected; nothing else may.
const (
	RequestResolving  = "resolving"
	RequestCandidates = "candidates"
	RequestPending    = "pending_confirmation"
	RequestConfirmed  = "confirmed"
	RequestCreating   = "creating"
	RequestWorking    = "working"
	RequestDone       = "done"
	RequestFailed     = "failed"
	RequestRejected   = "rejected"
)

// NewRoomRequest is a row to insert. Empty strings are NULL, a zero SessionID too.
type NewRoomRequest struct {
	Action, Status                          string
	TargetKind, Target, DisplayName, RoomID string
	Candidates                              json.RawMessage
	SessionID                               uuid.UUID
	Agent                                   string
}

// AddRoomRequest inserts a room request.
func AddRoomRequest(ctx context.Context, db DB, n NewRoomRequest) (RoomRequest, error) {
	var session *uuid.UUID
	if n.SessionID != uuid.Nil {
		session = &n.SessionID
	}
	var cands []byte
	if n.Candidates != nil {
		cands = n.Candidates
	}
	return one[RoomRequest](ctx, db, `
		INSERT INTO room_requests (action, status, target_kind, target, display_name, room_id, candidates, session_id, agent)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) RETURNING *`,
		n.Action, n.Status, nilIfEmpty(n.TargetKind), nilIfEmpty(n.Target), nilIfEmpty(n.DisplayName),
		nilIfEmpty(n.RoomID), cands, session, nilIfEmpty(n.Agent))
}

// RoomRequestByID returns one request, nil when there is none.
func RoomRequestByID(ctx context.Context, db DB, id int64) (*RoomRequest, error) {
	return maybe[RoomRequest](ctx, db, "SELECT * FROM room_requests WHERE id = $1", id)
}

// RoomRequests returns the requests in a status, oldest first; an empty status means all.
func RoomRequests(ctx context.Context, db DB, status string) ([]RoomRequest, error) {
	rows, err := db.Query(ctx, "SELECT * FROM room_requests WHERE $1 = '' OR status = $1 ORDER BY id", status)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByName[RoomRequest])
}

// CountRoomRequestsSince counts the open and invite requests of any status created since the
// time: the hourly cap. An accept does not count.
func CountRoomRequestsSince(ctx context.Context, db DB, since time.Time) (int, error) {
	var n int
	err := db.QueryRow(ctx, "SELECT count(*) FROM room_requests WHERE action IN ('open', 'invite') AND created_at > $1", since).Scan(&n)
	return n, err
}

// OpenAcceptRequest returns the id of the room's accept request that is not finished: waiting
// for the owner, confirmed or running.
func OpenAcceptRequest(ctx context.Context, db DB, roomID string) (id int64, ok bool, err error) {
	err = db.QueryRow(ctx, `
		SELECT id FROM room_requests
		WHERE action = 'accept' AND room_id = $1 AND status IN ('pending_confirmation', 'confirmed', 'working')
		ORDER BY id LIMIT 1`, roomID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	return id, err == nil, err
}

// KnownUserName returns the display name the directory has for a Facebook id (kind facebook) or a
// Matrix user id (kind matrix), empty when it has none.
func KnownUserName(ctx context.Context, db DB, kind, value string) (string, error) {
	column := "user_id"
	if kind == "facebook" {
		column = "facebook_id"
	}
	var name *string
	err := db.QueryRow(ctx, fmt.Sprintf(`
		SELECT display_name FROM users WHERE %s = $1 AND display_name IS NOT NULL
		ORDER BY last_seen_at DESC LIMIT 1`, column), value).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) || name == nil {
		return "", nilIfNoRows(err)
	}
	return *name, err
}

func nilIfNoRows(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	return err
}

// ResolveRoomRequest moves a resolving request to pending_confirmation with the person the
// bridge found. It reports whether the request was still resolving.
func ResolveRoomRequest(ctx context.Context, db DB, id int64, kind, target, displayName string) (bool, error) {
	tag, err := db.Exec(ctx, `
		UPDATE room_requests SET status = 'pending_confirmation', target_kind = $2, target = $3, display_name = $4, updated_at = now()
		WHERE id = $1 AND status = 'resolving'`, id, kind, target, nilIfEmpty(displayName))
	return tag.RowsAffected() == 1, err
}

// SetRequestCandidates moves a resolving request to candidates.
func SetRequestCandidates(ctx context.Context, db DB, id int64, candidates json.RawMessage) (bool, error) {
	tag, err := db.Exec(ctx, "UPDATE room_requests SET status = 'candidates', candidates = $2, updated_at = now() WHERE id = $1 AND status = 'resolving'", id, []byte(candidates))
	return tag.RowsAffected() == 1, err
}

// Pick is the person the owner chose among the candidates of a request.
type Pick struct{ Kind, Target, DisplayName string }

// DecideRoomRequest records the owner's decision on a request that waits for it, in the states
// pending_confirmation and candidates and no other: approve makes it confirmed, else rejected
// with the reason owner_declined. A Pick replaces the target. It reports whether the request
// waited for the decision.
func DecideRoomRequest(ctx context.Context, db DB, id int64, approve bool, by string, pick *Pick) (bool, error) {
	status, reason := RequestConfirmed, ""
	if !approve {
		status, reason = RequestRejected, "owner_declined"
	}
	var kind, target, name string
	if pick != nil {
		kind, target, name = pick.Kind, pick.Target, pick.DisplayName
	}
	tag, err := db.Exec(ctx, `
		UPDATE room_requests SET status = $2, reason = $3, decided_by = $4, decided_at = now(), updated_at = now(),
			target_kind = COALESCE($5::text, target_kind), target = COALESCE($6::text, target), display_name = COALESCE($7::text, display_name)
		WHERE id = $1 AND status IN ('pending_confirmation', 'candidates')`,
		id, status, nilIfEmpty(reason), by, nilIfEmpty(kind), nilIfEmpty(target), nilIfEmpty(name))
	return tag.RowsAffected() == 1, err
}

// RequestMove is what a status change writes beside the status: the reason, and the room when it
// is known. Moving to done sets done_at.
type RequestMove struct{ Reason, RoomID string }

// MoveRoomRequest changes the status from one state to another and reports whether the request
// was in the first.
func MoveRoomRequest(ctx context.Context, db DB, id int64, from, to string, m RequestMove) (bool, error) {
	tag, err := db.Exec(ctx, `
		UPDATE room_requests SET status = $3, reason = $4, room_id = COALESCE($5::text, room_id), updated_at = now(),
			done_at = CASE WHEN $3 = 'done' THEN now() ELSE done_at END
		WHERE id = $1 AND status = $2`, id, from, to, nilIfEmpty(m.Reason), nilIfEmpty(m.RoomID))
	return tag.RowsAffected() == 1, err
}

// ClaimRoomRequests moves every request in a state to another and returns them, oldest first.
// Run it in a transaction when the move must not be seen before the caller has the rows.
func ClaimRoomRequests(ctx context.Context, db DB, from, to string) ([]RoomRequest, error) {
	rows, err := db.Query(ctx, `
		UPDATE room_requests SET status = $2, updated_at = now()
		WHERE id IN (SELECT id FROM room_requests WHERE status = $1 FOR UPDATE SKIP LOCKED)
		RETURNING *`, from, to)
	if err != nil {
		return nil, err
	}
	got, err := pgx.CollectRows(rows, pgx.RowToStructByName[RoomRequest])
	slices.SortFunc(got, func(a, b RoomRequest) int { return int(a.ID - b.ID) })
	return got, err
}

// JoinableRoomIDs returns the rooms the bot opened itself: the rooms of open requests that are
// working or done. An invite to one of them is joined without an allow rule; the owner approved
// the request.
func JoinableRoomIDs(ctx context.Context, db DB) (map[string]bool, error) {
	rows, err := db.Query(ctx, `
		SELECT DISTINCT room_id FROM room_requests
		WHERE action = 'open' AND status IN ('working', 'done') AND room_id IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	own := make(map[string]bool, len(ids))
	for _, id := range ids {
		own[id] = true
	}
	return own, err
}
