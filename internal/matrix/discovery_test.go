package matrix

import (
	"testing"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/matrix/fakesynapse"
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

func TestClassify_Kinds(t *testing.T) {
	for roomType, kind := range map[string]string{"dm": "dm", "group": "group", "space": "infrastructure", "personal_filtering_space": "infrastructure", "": "group"} {
		if got := classify([]rawEvent{bridgeState(roomType, nil)}, []string{bot}, nil).Kind; got != kind {
			t.Errorf("%q -> %s, want %s", roomType, got, kind)
		}
	}
	if got := classify([]rawEvent{member(alice, "A")}, []string{bot}, nil).Kind; got != "matrix" {
		t.Errorf("no bridge -> %s", got)
	}
	alt := state("uk.half-shot.bridge", "x", map[string]any{"com.beeper.room_type.v2": "dm"})
	if got := classify([]rawEvent{alt}, nil, nil).Kind; got != "dm" {
		t.Errorf("alt bridge type -> %s", got)
	}
}

func TestClassify_EncryptedAndMessageRequest(t *testing.T) {
	info := classify([]rawEvent{state("m.room.encryption", "", map[string]any{}), bridgeState("dm", map[string]any{"com.beeper.message_request": true})}, nil, nil)
	if !info.Encrypted || !info.MessageRequest {
		t.Errorf("%+v", info)
	}
	if info := classify(nil, nil, nil); info.Encrypted || info.MessageRequest {
		t.Errorf("%+v", info)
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
	if got := classify(members, self, bots).MemberCount; got != 3 {
		t.Errorf("member count = %d", got)
	}
}

func TestClassify_LatestBridgeEventWins(t *testing.T) {
	got := classify([]rawEvent{bridgeState("dm", nil), bridgeState("group", nil)}, nil, nil).Kind
	if got != "group" {
		t.Errorf("kind = %s", got)
	}
}

var _ = fakesynapse.State
