package store_test

import (
	"testing"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

func str(s string) *string { return &s }

func TestEffectiveAgent(t *testing.T) {
	for _, c := range []struct {
		name     string
		room, df *string
		want     string
		ok       bool
	}{
		{"room first", str("a/room"), str("a/default"), "a/room", true},
		{"default", nil, str("a/default"), "a/default", true},
		{"empty room agent is none", str(""), str("a/default"), "a/default", true},
		{"nothing assigned", nil, nil, "", false},
		{"empty default", nil, str(""), "", false},
		{"not namespace/name", str("room-only"), str("a/default"), "", false},
		{"too many parts", str("a/b/c"), nil, "", false},
		{"empty part", nil, str("/name"), "", false},
	} {
		got, ok := store.EffectiveAgent(store.RoomSettings{Agent: c.room}, store.Settings{DefaultAgent: c.df})
		if got != c.want || ok != c.ok {
			t.Errorf("%s: %q %v", c.name, got, ok)
		}
	}
}
