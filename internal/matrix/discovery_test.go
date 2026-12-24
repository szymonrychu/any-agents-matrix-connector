package matrix

import (
	"testing"
)

func state(eventType, key string, content map[string]any) rawEvent {
	return rawEvent{Type: eventType, StateKey: &key, Content: content}
}

func member(id, name string) rawEvent {
	return state("m.room.member", id, map[string]any{"membership": "join", "displayname": name})
}

func bridgeState(roomType string, channel map[string]any) rawEvent {
	c := map[string]any{"com.beeper.room_type.v2": roomType}
	if channel != nil {
		c["channel"] = channel
	}
	return state("m.bridge", "x", c)
}

func TestClassify_Encrypted(t *testing.T) {
	if !classify([]rawEvent{state("m.room.encryption", "", map[string]any{})}, nil, nil).Encrypted {
		t.Error("an encryption event does not mark the room")
	}
}

func TestClassify_NameFallbacks(t *testing.T) {
	members := []rawEvent{member(bot, "Bot"), member(bridge, "Bridge"), member(alice, "Alice")}
	self, bots := []string{bot}, []string{bridge}
	if got := classify(append([]rawEvent{state("m.room.name", "", map[string]any{"name": "Named"}), bridgeState("dm", map[string]any{"displayname": "Chan"})}, members...), self, bots).Name; got != "Named" {
		t.Errorf("room name: %s", got)
	}
	if got := classify(append([]rawEvent{bridgeState("dm", map[string]any{"displayname": "Chan"})}, members...), self, bots).Name; got != "Chan" {
		t.Errorf("channel name: %s", got)
	}
	if got := classify(members, self, bots).Name; got != "Alice" {
		t.Errorf("single other member: %s", got)
	}
	if got := classify(append(members, member("@carol:example.com", "Carol")), self, bots).Name; got != "" {
		t.Errorf("two other members: %q", got)
	}
	if got := len(classify(members, self, bots).Members); got != 3 {
		t.Errorf("member count = %d", got)
	}
}

func TestClassify_LatestBridgeEventWins(t *testing.T) {
	got := classify([]rawEvent{bridgeState("dm", map[string]any{"displayname": "Old"}), bridgeState("dm", map[string]any{"displayname": "New"})}, nil, nil).Name
	if got != "New" {
		t.Errorf("name = %s", got)
	}
}
