package matrix

import (
	"context"
	"slices"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
)

const (
	bridgeType     = "m.bridge"
	bridgeTypeAlt  = "uk.half-shot.bridge"
	typeMember     = "m.room.member"
	typeName       = "m.room.name"
	typeEncryption = "m.room.encryption"
	membershipJoin = "join"
)

// RoomInfo reads what the room is called and who is in it. The bot, the connector's other own ids
// and the bridge's bots do not name a room.
func (c *Client) RoomInfo(ctx context.Context, roomID string) (contract.RoomInfo, error) {
	state, err := c.roomState(ctx, roomID)
	if err != nil {
		return contract.RoomInfo{}, err
	}
	return classify(state, append([]string{c.con.UserID}, c.con.SelfIDs...), c.con.BotIDs), nil
}

// classify reads a room's full state: name, encryption and joined members. The name is the room's
// name, the bridge channel's name, or the one other member's name, in that order.
func classify(state []rawEvent, selfIDs, bridgeBots []string) contract.RoomInfo {
	var channel map[string]any
	info := contract.RoomInfo{Members: map[string]string{}}
	for _, e := range state {
		switch e.Type {
		case bridgeType, bridgeTypeAlt:
			channel = sub(e.Content, "channel")
		case typeEncryption:
			info.Encrypted = true
		case typeName:
			info.Name = nameOf(e)
		case typeMember:
			if e.StateKey != nil && e.membership() == membershipJoin {
				info.Members[*e.StateKey], _ = str(e.Content, "displayname")
			}
		}
	}
	if info.Name == "" {
		info.Name = str2(channel, "displayname")
	}
	if info.Name == "" {
		var others []string
		for id, name := range info.Members {
			if !slices.Contains(selfIDs, id) && !slices.Contains(bridgeBots, id) {
				others = append(others, name)
			}
		}
		if len(others) == 1 {
			info.Name = others[0]
		}
	}
	return info
}

func nameOf(e rawEvent) string {
	name, _ := str(e.Content, "name")
	return name
}
