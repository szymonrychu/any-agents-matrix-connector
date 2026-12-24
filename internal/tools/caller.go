package tools

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
)

// The headers the gateway adds with sessionHeaders; they count only behind the token.
const (
	headerNamespace  = "X-Aaso-Namespace"
	headerSession    = "X-Aaso-Session"
	headerSessionUID = "X-Aaso-Session-Uid"
)

// keyPrefix starts the key of a session of a room, see contract.Room.Key.
const keyPrefix = "matrix/"

// Resolver finds the room of the session that calls a tool.
type Resolver struct {
	Directory contract.Directory
	Operator  contract.Operator
	Clients   contract.Clients
}

func refusal(code, message string) *contract.ToolError {
	return &contract.ToolError{Code: code, Message: message}
}

func unknownSession() *contract.ToolError {
	return refusal("unknown_session", "this call comes from no session that has a room")
}

func unavailable() *contract.ToolError {
	return refusal("unavailable", "a system the connector needs cannot be reached; try again later")
}

// Target asks the operator about the session of the headers, with the token of each pool that the
// rooms of its namespace use. It accepts the answer only when the uid is that of the headers and
// the key names a room object of the pool that answered. Nothing is kept.
func (r *Resolver) Target(ctx context.Context, h http.Header) (contract.Target, error) {
	namespace, session, uid := h.Get(headerNamespace), h.Get(headerSession), h.Get(headerSessionUID)
	if namespace == "" || session == "" || uid == "" {
		return contract.Target{}, unknownSession()
	}
	asked := map[string]bool{}
	for _, room := range r.Directory.Rooms(namespace) {
		pool := room.PoolRef
		if asked[pool] {
			continue
		}
		asked[pool] = true
		var info contract.SessionInfo
		token, err := r.Directory.PoolToken(ctx, namespace, pool)
		if err == nil {
			info, err = r.Operator.Session(ctx, token, namespace, session)
		}
		switch {
		case errors.Is(err, contract.ErrOperatorNotFound):
			continue
		case err != nil:
			return contract.Target{}, reachable(err)
		}
		return r.accept(namespace, session, uid, pool, info)
	}
	return contract.Target{}, unknownSession()
}

func (r *Resolver) accept(namespace, session, uid, pool string, info contract.SessionInfo) (contract.Target, error) {
	name, isRoom := strings.CutPrefix(info.Key, keyPrefix)
	if info.UID != uid || !isRoom {
		return contract.Target{}, unknownSession()
	}
	room, found := r.Directory.Room(namespace, name)
	if !found {
		return contract.Target{}, refusal("room_gone", "the room of this session is no longer served")
	}
	if room.PoolRef != pool {
		return contract.Target{}, unknownSession()
	}
	client, connector, found := r.Clients.Matrix(namespace, room.Connector)
	if !found {
		return contract.Target{}, unavailable()
	}
	return contract.Target{Namespace: namespace, Session: session, UID: uid, Room: room, Connector: connector, Matrix: client}, nil
}

// reachable makes the refusal "unavailable" of an *contract.Unavailable; any other error stays.
func reachable(err error) error {
	var u *contract.Unavailable
	if errors.As(err, &u) {
		return unavailable()
	}
	return err
}

// target is the target that the server put into the context of a tool call.
func target(ctx context.Context) (contract.Target, error) {
	t, ok := contract.TargetFrom(ctx)
	if !ok {
		return contract.Target{}, errors.New("tool call without a target")
	}
	return t, nil
}

// RoomEvent reads the event that an agent names. Every such id goes through it, so that nothing
// is done with an event of another room.
func RoomEvent(ctx context.Context, t contract.Target, eventID string) (json.RawMessage, error) {
	unknown := refusal("unknown_event", "no event of this room has that id")
	if !strings.HasPrefix(eventID, "$") {
		return nil, unknown
	}
	raw, err := t.Matrix.Event(ctx, t.Room.RoomID, eventID)
	if errors.Is(err, contract.ErrMatrixNotFound) {
		return nil, unknown
	}
	return raw, reachable(err)
}

// own says whether the sender is the bot, as itself or as the bridge shows it.
func own(t contract.Target, sender string) bool {
	return sender == t.Connector.UserID || slices.Contains(t.Connector.SelfIDs, sender)
}

// visible says whether the agent may see what the sender wrote.
func visible(t contract.Target, sender string) bool { return own(t, sender) || t.Room.Allows(sender) }
