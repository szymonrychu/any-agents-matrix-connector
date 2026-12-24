package api

import (
	"context"
	"net/http"
	"slices"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

func notAllowed(why string) *apiError {
	return fail(http.StatusForbidden, "actor_not_allowed", "A session may not do this.").detail(why)
}

// sessionLimits are the two limits of a session that allows a chat or approves a request. Persons
// have none. The room is the chat that is allowed; request is the request that is approved.
func (s *Server) sessionLimits(ctx context.Context, a *actor, snap *settings.Snapshot, room string, request *store.RoomRequest) error {
	if a.person {
		return nil
	}
	sessions := a.sessions()
	if request != nil {
		switch {
		case request.SessionID == nil || request.Agent == nil:
			return notAllowed("the request does not say who made it")
		case slices.Contains(sessions, *request.SessionID) || *request.Agent == a.agent:
			return notAllowed("the request was made by this session, one that started it, or its agent")
		}
	}
	if room != "" {
		made, err := store.RoomRequestedBy(ctx, s.d.Pool, room, sessions, a.agent)
		if err != nil {
			return err
		}
		if made {
			return notAllowed("a request about this chat was made by this session, one that started it, or its agent")
		}
	}
	served, err := store.RoomsServedBy(ctx, s.d.Pool, sessions)
	if err != nil {
		return err
	}
	owner := snap.Connector().OwnerRoom
	for _, r := range served {
		if owner == "" || r != owner {
			return notAllowed("this session, or one that started it, serves or has served another chat")
		}
	}
	return nil
}
