package roomreq

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

// The refusals of Decide.
var (
	ErrNotFound     = errors.New("room request: no such request")
	ErrNotWaiting   = errors.New("room request: not waiting for a decision")
	ErrBadCandidate = errors.New("room request: the candidate does not fit the request")
)

// Decide records the owner's decision on a request that waits for it: approve confirms it, else
// it is rejected. A request with candidates needs the index of the person the owner picked when it
// is approved; a request without candidates takes none. A request decides once; it is the only
// way to confirmed and nothing else may set that status.
func Decide(ctx context.Context, p *pgxpool.Pool, id int64, approve bool, candidate *int, by string) error {
	return store.InTx(ctx, p, func(tx pgx.Tx) error {
		row, err := store.RoomRequestByID(ctx, tx, id)
		if err != nil {
			return err
		}
		if row == nil {
			return ErrNotFound
		}
		var pick *store.Pick
		switch row.Status {
		case store.RequestPending:
			if candidate != nil {
				return ErrBadCandidate
			}
		case store.RequestCandidates:
			if approve {
				if pick, err = pickOf(row, candidate); err != nil {
					return err
				}
			} else if candidate != nil {
				return ErrBadCandidate
			}
		default:
			return ErrNotWaiting
		}
		ok, err := store.DecideRoomRequest(ctx, tx, id, approve, by, pick)
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotWaiting
		}
		return nil
	})
}

// pickOf returns the person at the index: a Facebook person when the bridge gave an id, else the
// Matrix user.
func pickOf(row *store.RoomRequest, index *int) (*store.Pick, error) {
	var cands []candidate
	if index == nil || json.Unmarshal(row.Candidates, &cands) != nil || *index < 0 || *index >= len(cands) {
		return nil, ErrBadCandidate
	}
	c := cands[*index]
	switch {
	case c.FacebookID != nil && *c.FacebookID != "":
		return &store.Pick{Kind: "facebook", Target: *c.FacebookID, DisplayName: c.DisplayName}, nil
	case c.UserID != nil && *c.UserID != "":
		return &store.Pick{Kind: "matrix", Target: *c.UserID, DisplayName: c.DisplayName}, nil
	}
	return nil, ErrBadCandidate
}
