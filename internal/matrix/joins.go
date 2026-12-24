package matrix

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/errkind"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

// joinInvites joins every invite the intake approves and every invite to a room the bot opened
// itself for an approved room request (as OLD, a deny rule does not stop the second kind: the
// owner approved that chat). A join that fails stays an invite and is
// tried again after the next sync. Only a refused token ends the call with an error.
func (s *Syncer) joinInvites(ctx context.Context) error {
	rooms, err := store.ListRooms(ctx, s.p)
	if err != nil {
		return err
	}
	own, err := store.JoinableRoomIDs(ctx, s.p)
	if err != nil {
		return err
	}
	for _, r := range rooms {
		if r.Membership != membershipInvite {
			continue
		}
		ok := own[r.RoomID]
		if !ok {
			snap, err := s.src.Current(ctx)
			if err != nil {
				return err
			}
			if ok, err = s.in.MayJoin(ctx, s.p, snap, r); err != nil {
				return err
			}
		}
		if !ok {
			continue
		}
		if err := s.c.Join(ctx, r.RoomID); err != nil {
			if errors.Is(err, contract.ErrMatrixAuth) || ctx.Err() != nil {
				return err
			}
			s.log.Warn("join failed, trying again after the next sync", slog.String("room", r.RoomID), slog.String("error_kind", errkind.Of(err)))
		}
	}
	return nil
}

func isJoinOf(e rawEvent, userID string) bool {
	return e.Type == typeMember && e.StateKey != nil && *e.StateKey == userID && e.membership() == membershipJoin
}

// isOwnJoin is the user joining the room, as against changing the profile while joined.
func isOwnJoin(e rawEvent, userID string) bool {
	return isJoinOf(e, userID) && str2(sub(e.Unsigned, "prev_content"), "membership") != membershipJoin
}

// afterJoin returns the timeline events after the user's join: by order when the join is in the
// timeline, else by timestamp against the join in the state block. History from before the join
// never starts a turn.
func afterJoin(state, timeline []rawEvent, userID string) []rawEvent {
	for i := len(timeline) - 1; i >= 0; i-- {
		if isJoinOf(timeline[i], userID) {
			return timeline[i+1:]
		}
	}
	var joinedAt time.Time
	for _, e := range state {
		if isJoinOf(e, userID) && e.at().After(joinedAt) {
			joinedAt = e.at()
		}
	}
	if joinedAt.IsZero() {
		return timeline
	}
	var out []rawEvent
	for _, e := range timeline {
		if e.at().IsZero() || !e.at().Before(joinedAt) {
			out = append(out, e)
		}
	}
	return out
}
