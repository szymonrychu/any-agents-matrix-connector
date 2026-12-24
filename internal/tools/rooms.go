package tools

import (
	"cmp"
	"context"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

const roomsDescription = `List the rooms this session may post to: its own room, or while it has none the rooms where an agent ` +
	`may start a chat (agents_may_initiate). A room with hidden names is named with the pseudonyms of its people.`

type roomOut struct {
	RoomID             string  `json:"room_id"`
	Name               *string `json:"name"`
	Kind               *string `json:"kind"`
	Bound              bool    `json:"bound"`
	AgentsMayInitiate  bool    `json:"agents_may_initiate"`
	AgentsMaySendFiles bool    `json:"agents_may_send_files"`
}

type roomsOut struct {
	Rooms []roomOut `json:"rooms"`
}

func (c *Chat) rooms(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, roomsOut, error) {
	caller, err := caller(ctx)
	if err != nil {
		return nil, roomsOut{}, err
	}
	own, err := store.ActiveBindingForSession(ctx, c.p, caller.SessionID)
	if err != nil {
		return nil, roomsOut{}, err
	}
	all, err := store.ListRooms(ctx, c.p)
	if err != nil {
		return nil, roomsOut{}, err
	}
	snap, err := c.src.Current(ctx)
	if err != nil {
		return nil, roomsOut{}, err
	}
	out := roomsOut{Rooms: []roomOut{}}
	for _, room := range all {
		if reason, err := c.sp.AgentMaySend(ctx, c.p, snap, room.RoomID); err != nil || reason != "" {
			continue
		}
		settings := snap.Room(room.RoomID)
		bound := own != nil && own.RoomID == room.RoomID
		if own != nil && !bound {
			continue // a session with a room may post to it only
		}
		if !bound {
			other, err := store.ActiveBindingForRoom(ctx, c.p, room.RoomID)
			if err != nil {
				return nil, roomsOut{}, err
			}
			if other != nil || !settings.AgentsMayInitiate {
				continue
			}
		}
		name := room.Name
		if settings.AnonymizeNames {
			if name, err = c.hiddenName(ctx, room); err != nil {
				return nil, roomsOut{}, err
			}
		}
		out.Rooms = append(out.Rooms, roomOut{
			RoomID: room.RoomID, Name: name, Kind: room.Kind, Bound: bound,
			AgentsMayInitiate: settings.AgentsMayInitiate, AgentsMaySendFiles: settings.AgentsMaySendFiles,
		})
	}
	slices.SortFunc(out.Rooms, func(a, b roomOut) int {
		return cmp.Or(
			cmp.Compare(boolRank(!a.Bound), boolRank(!b.Bound)),
			cmp.Compare(boolRank(a.Name == nil), boolRank(b.Name == nil)),
			cmp.Compare(deref(a.Name), deref(b.Name)),
			cmp.Compare(a.RoomID, b.RoomID),
		)
	})
	return nil, out, nil
}

func boolRank(b bool) int {
	if b {
		return 1
	}
	return 0
}

// hiddenName names a room with the pseudonyms of its people instead of their names.
func (c *Chat) hiddenName(ctx context.Context, room store.Room) (*string, error) {
	members, err := store.RoomMembers(ctx, c.p, room.RoomID)
	if err != nil {
		return nil, err
	}
	people := make([]store.RoomMember, len(members))
	for n, m := range members {
		people[n] = store.RoomMember{RoomID: room.RoomID, UserID: m.UserID, Membership: m.Membership, DisplayName: m.DisplayName}
	}
	name := c.labeler.Room(deref(room.Name), deref(room.Kind), people, append(c.cfg.SelfIDs(), c.cfg.BridgeBots...))
	if name == "" {
		return nil, nil
	}
	return &name, nil
}
