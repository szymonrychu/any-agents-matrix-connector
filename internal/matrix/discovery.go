package matrix

import (
	"slices"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

const (
	bridgeType       = "m.bridge"
	bridgeTypeAlt    = "uk.half-shot.bridge"
	roomTypeKey      = "com.beeper.room_type.v2"
	messageRequest   = "com.beeper.message_request"
	typeMember       = "m.room.member"
	typeRedaction    = "m.room.redaction"
	typeName         = "m.room.name"
	typeAlias        = "m.room.canonical_alias"
	typeEncryption   = "m.room.encryption"
	typeReaction     = "m.reaction"
	kindDM           = "dm"
	kindGroup        = "group"
	kindMatrix       = "matrix"
	kindInfra        = "infrastructure"
	membershipJoin   = "join"
	membershipInvite = "invite"
)

// classify reads a room's full state: its kind from the bridge event (a room without one is a
// plain Matrix room), name, alias, encryption and joined members. The name is the room's name, the
// bridge channel's name, or the one other member's name, in that order.
func classify(state []rawEvent, selfIDs, bridgeBots []string) store.RoomInfo {
	var bridge map[string]any
	var info store.RoomInfo
	members := map[string]string{}
	for _, e := range state {
		switch e.Type {
		case bridgeType, bridgeTypeAlt:
			bridge = e.Content
		case typeEncryption:
			info.Encrypted = true
		case typeName:
			info.Name = nameOf(e)
		case typeAlias:
			info.Alias, _ = str(e.Content, "alias")
		case typeMember:
			if e.StateKey != nil && e.membership() == membershipJoin {
				members[*e.StateKey], _ = str(e.Content, "displayname")
			}
		}
	}
	info.Kind = kindMatrix
	var channel map[string]any
	if bridge != nil {
		switch str2(bridge, roomTypeKey) {
		case kindDM:
			info.Kind = kindDM
		case "space", "personal_filtering_space":
			info.Kind = kindInfra
		default:
			info.Kind = kindGroup
		}
		channel = sub(bridge, "channel")
		info.MessageRequest, _ = channel[messageRequest].(bool)
	}
	if info.Name == "" {
		info.Name = str2(channel, "displayname")
	}
	if info.Name == "" {
		var others []string
		for id, name := range members {
			if !slices.Contains(selfIDs, id) && !slices.Contains(bridgeBots, id) {
				others = append(others, name)
			}
		}
		if len(others) == 1 {
			info.Name = others[0]
		}
	}
	info.MemberCount = len(members)
	return info
}

func nameOf(e rawEvent) string {
	name, _ := str(e.Content, "name")
	return name
}

// roomName is the name that the m.room.name event among the events sets, empty without one.
func roomName(events []rawEvent) string {
	name := ""
	for _, e := range events {
		if e.Type == typeName {
			name = nameOf(e)
		}
	}
	return name
}

// memberships reads every membership event of the events, the later one winning.
func memberships(events []rawEvent) map[string]store.MemberState {
	out := map[string]store.MemberState{}
	for _, e := range events {
		if e.Type != typeMember || e.StateKey == nil || e.membership() == "" {
			continue
		}
		name, _ := str(e.Content, "displayname")
		out[*e.StateKey] = store.MemberState{DisplayName: name, Membership: e.membership()}
	}
	return out
}
