package settings_test

import (
	"strings"
	"testing"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

func TestSnapshot_EffectiveAgentWith(t *testing.T) {
	own, def := "ns/own", "ns/default"
	snap := settings.NewSnapshot(settings.Data{
		Connector: settings.Connector{DefaultAgent: def},
		Rooms:     map[string]store.RoomSettings{"!a:example.com": {RoomID: "!a:example.com", Agent: &own}},
	})
	for name, c := range map[string]struct {
		room, agent, want string
		ok                bool
	}{
		"the room's own agent":             {"!a:example.com", "", "ns/own", true},
		"an agent chosen on the page":      {"!a:example.com", "ns/chosen", "ns/chosen", true},
		"the default of a room without":    {"!b:example.com", "", "ns/default", true},
		"a chosen agent beats the default": {"!b:example.com", "ns/chosen", "ns/chosen", true},
		"a chosen name that is no agent":   {"!b:example.com", "nonsense", "", false},
	} {
		got, ok := snap.EffectiveAgentWith(c.room, c.agent)
		if got != c.want || ok != c.ok {
			t.Errorf("%s: got %q %v, want %q %v", name, got, ok, c.want, c.ok)
		}
	}
	if got, ok := snap.EffectiveAgent("!a:example.com"); got != "ns/own" || !ok {
		t.Errorf("EffectiveAgent = %q %v", got, ok)
	}
}

// A rule that has no number yet (0) sorts after all numbered ones, and the unnumbered keep the
// order they came in.
func TestSnapshot_RulesWithoutANumberSortLastAndStably(t *testing.T) {
	snap := settings.NewSnapshot(settings.Data{Rules: []store.AccessRule{
		{Value: "n1"}, {ID: 7, Value: "a"}, {Value: "n2"}, {ID: 3, Value: "b"}, {Value: "n3"},
	}})
	var got []string
	for _, r := range snap.Rules() {
		got = append(got, r.Value)
	}
	if want := "b a n1 n2 n3"; strings.Join(got, " ") != want {
		t.Errorf("order = %v, want %s", got, want)
	}
}
