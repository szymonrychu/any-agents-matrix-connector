// Package settingstest holds the conformance suite that every implementation of settings.Store
// has to pass, and helpers for the tests of the components that read settings.
package settingstest

import (
	"errors"
	"slices"
	"testing"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

// Factory returns an empty store whose connector values are v: no room settings, no rule, no
// default agent, no preamble and no agent right.
type Factory func(t *testing.T, v settings.Values) settings.Store

func ptr[T any](v T) *T { return &v }

func current(t *testing.T, s settings.Source) *settings.Snapshot {
	t.Helper()
	snap, err := s.Current(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

// Run runs the suite against the stores that newStore makes; every subtest gets its own.
func Run(t *testing.T, newStore Factory) {
	t.Helper()
	tests := []struct {
		name string
		run  func(t *testing.T, s settings.Store)
	}{
		{"an empty store has the defaults", emptyStore},
		{"the connector values are those of the store", connectorValues},
		{"a patch keeps the fields that it does not name", patchKeeps},
		{"a patch that names a field changes or clears it", patchChanges},
		{"the version of a room changes with every write", versionChanges},
		{"a patch with an old version is stale and changes nothing", staleRefused},
		{"a patch with the current version is applied", currentVersionApplied},
		{"a room without settings has the version 0", firstVersion},
		{"a snapshot does not change after a write", snapshotIsImmutable},
		{"rules come in the order of their numbers", rulesInOrder},
		{"a rule that exists is refused with a typed error", ruleExists},
		{"a rule is deleted once", ruleDeleted},
		{"the preamble of a rule is set and removed", rulePreamble},
		{"the connector settings are patched", connectorPatched},
		{"the right to request rooms is set per agent", agentRights},
		{"the effective agent is the room's, else the default", effectiveAgent},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) { tc.run(t, newStore(t, settings.DefaultValues())) })
	}
	t.Run("the connector values of the store are read back", func(t *testing.T) {
		v := settings.DefaultValues()
		v.DefaultPolicy, v.GroupTrigger, v.OwnerRoom = "allow", "all", "!owner:example.com"
		v.Limits.Turns.MaxQueuedPerRoom = 7
		snap := current(t, newStore(t, v))
		got := snap.Connector()
		if got.DefaultPolicy != "allow" || got.GroupTrigger != "all" || got.OwnerRoom != "!owner:example.com" || got.Limits.Turns.MaxQueuedPerRoom != 7 {
			t.Fatalf("connector = %+v", got)
		}
	})
}

func emptyStore(t *testing.T, s settings.Store) {
	snap := current(t, s)
	room := snap.Room("!a:example.com")
	if room.RoomID != "!a:example.com" || room.Agent != nil || room.Trigger != nil || room.Paused || room.AgentsMayInitiate ||
		room.AgentsMaySendFiles || room.AnonymizeNames || room.AgentAliases == nil || len(room.AgentAliases) != 0 {
		t.Errorf("room = %+v, want the defaults", room)
	}
	if len(snap.Rules()) != 0 || snap.AgentMayRequestRooms("ns/a") {
		t.Errorf("rules %v, right %v", snap.Rules(), snap.AgentMayRequestRooms("ns/a"))
	}
	if agent, ok := snap.EffectiveAgent("!a:example.com"); ok || agent != "" {
		t.Errorf("effective agent = %q, %v", agent, ok)
	}
	if c := snap.Connector(); c.DefaultAgent != "" || c.Preamble != "" {
		t.Errorf("connector = %+v", c)
	}
}

func connectorValues(t *testing.T, s settings.Store) {
	want := settings.DefaultValues()
	got := current(t, s).Connector()
	if got.Values != want {
		t.Errorf("values = %+v, want %+v", got.Values, want)
	}
}

const roomA = "!a:example.com"

func patchKeeps(t *testing.T, s settings.Store) {
	ctx := t.Context()
	if err := s.PatchRoom(ctx, roomA, store.RoomSettingsPatch{Agent: store.Put("ns/one"), Trigger: store.Put("all"),
		AgentsMayInitiate: store.Put(true), AnonymizeNames: store.Put(true), Paused: store.Put(true),
		AgentAliases: store.Put([]string{"helper"})}, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.PatchRoom(ctx, roomA, store.RoomSettingsPatch{AgentsMaySendFiles: store.Put(true)}, nil); err != nil {
		t.Fatal(err)
	}
	r := current(t, s).Room(roomA)
	if r.Agent == nil || *r.Agent != "ns/one" || r.Trigger == nil || *r.Trigger != "all" || !r.AgentsMayInitiate ||
		!r.AgentsMaySendFiles || !r.AnonymizeNames || !r.Paused || !slices.Equal(r.AgentAliases, []string{"helper"}) {
		t.Errorf("room = %+v", r)
	}
}

func patchChanges(t *testing.T, s settings.Store) {
	ctx := t.Context()
	_ = s.PatchRoom(ctx, roomA, store.RoomSettingsPatch{Agent: store.Put("ns/one"), Trigger: store.Put("all"),
		AgentAliases: store.Put([]string{"x"}), Paused: store.Put(true)}, nil)
	if err := s.PatchRoom(ctx, roomA, store.RoomSettingsPatch{Agent: store.Put(""), Trigger: store.Put(""),
		AgentAliases: store.Put([]string{}), Paused: store.Put(false)}, nil); err != nil {
		t.Fatal(err)
	}
	r := current(t, s).Room(roomA)
	if r.Agent != nil || r.Trigger != nil || r.Paused || len(r.AgentAliases) != 0 {
		t.Errorf("room = %+v, want cleared", r)
	}
}

func versionChanges(t *testing.T, s settings.Store) {
	ctx := t.Context()
	seen := map[string]bool{current(t, s).RoomVersion(roomA): true}
	for _, on := range []bool{true, false, true} {
		if err := s.PatchRoom(ctx, roomA, store.RoomSettingsPatch{Paused: store.Put(on)}, nil); err != nil {
			t.Fatal(err)
		}
		v := current(t, s).RoomVersion(roomA)
		if seen[v] {
			t.Fatalf("version %q came twice", v)
		}
		seen[v] = true
	}
}

func staleRefused(t *testing.T, s settings.Store) {
	ctx := t.Context()
	_ = s.PatchRoom(ctx, roomA, store.RoomSettingsPatch{AgentsMayInitiate: store.Put(true)}, nil)
	old := current(t, s).RoomVersion(roomA)
	_ = s.PatchRoom(ctx, roomA, store.RoomSettingsPatch{Paused: store.Put(true)}, nil)
	err := s.PatchRoom(ctx, roomA, store.RoomSettingsPatch{Paused: store.Put(false), AgentsMayInitiate: store.Put(false)}, &old)
	if !errors.Is(err, settings.ErrStale) {
		t.Fatalf("error = %v, want ErrStale", err)
	}
	if r := current(t, s).Room(roomA); !r.Paused || !r.AgentsMayInitiate {
		t.Errorf("a stale patch changed the room: %+v", r)
	}
}

func currentVersionApplied(t *testing.T, s settings.Store) {
	ctx := t.Context()
	_ = s.PatchRoom(ctx, roomA, store.RoomSettingsPatch{AgentsMayInitiate: store.Put(true)}, nil)
	v := current(t, s).RoomVersion(roomA)
	if err := s.PatchRoom(ctx, roomA, store.RoomSettingsPatch{Paused: store.Put(true)}, &v); err != nil {
		t.Fatal(err)
	}
	if !current(t, s).Room(roomA).Paused {
		t.Error("the patch with the current version was not applied")
	}
}

func firstVersion(t *testing.T, s settings.Store) {
	snap := current(t, s)
	v := snap.RoomVersion(roomA)
	if v != "0" {
		t.Fatalf("version of a room without settings = %q, want 0", v)
	}
	if err := s.PatchRoom(t.Context(), roomA, store.RoomSettingsPatch{Paused: store.Put(true)}, &v); err != nil {
		t.Fatal(err)
	}
	if err := s.PatchRoom(t.Context(), roomA, store.RoomSettingsPatch{Paused: store.Put(false)}, &v); !errors.Is(err, settings.ErrStale) {
		t.Errorf("error = %v, want ErrStale: the room has settings now", err)
	}
}

func snapshotIsImmutable(t *testing.T, s settings.Store) {
	ctx := t.Context()
	before := current(t, s)
	_ = s.PatchRoom(ctx, roomA, store.RoomSettingsPatch{Paused: store.Put(true)}, nil)
	_, _ = s.AddRule(ctx, store.AccessRule{List: "allow", Kind: "room", Value: roomA})
	_ = s.PatchConnector(ctx, settings.ConnectorPatch{DefaultAgent: store.Put("ns/one")})
	_ = s.SetAgentRight(ctx, "ns/one", true)
	if before.Room(roomA).Paused || len(before.Rules()) != 0 || before.Connector().DefaultAgent != "" || before.AgentMayRequestRooms("ns/one") {
		t.Error("a snapshot that was taken before the writes shows them")
	}
	rules := current(t, s).Rules()
	rules[0].Value = "changed"
	if current(t, s).Rules()[0].Value != roomA {
		t.Error("a caller changed the rules of the snapshot")
	}
}

func rulesInOrder(t *testing.T, s settings.Store) {
	ctx := t.Context()
	var ids []int64
	for _, v := range []string{"!1:example.com", "!2:example.com", "!3:example.com"} {
		r, err := s.AddRule(ctx, store.AccessRule{List: "allow", Kind: "room", Value: v, Note: ptr("n")})
		if err != nil {
			t.Fatal(err)
		}
		if r.ID < 1 || r.CreatedAt.IsZero() {
			t.Fatalf("rule = %+v", r)
		}
		ids = append(ids, r.ID)
	}
	if !slices.IsSorted(ids) || ids[0] == ids[1] || ids[1] == ids[2] {
		t.Fatalf("ids %v are not growing", ids)
	}
	got := current(t, s).Rules()
	if len(got) != 3 || got[0].ID != ids[0] || got[2].Value != "!3:example.com" || got[0].Note == nil || *got[0].Note != "n" {
		t.Errorf("rules = %+v", got)
	}
}

func ruleExists(t *testing.T, s settings.Store) {
	ctx := t.Context()
	if _, err := s.AddRule(ctx, store.AccessRule{List: "deny", Kind: "alias", Value: "#x:example.com"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddRule(ctx, store.AccessRule{List: "deny", Kind: "alias", Value: "#x:example.com", Note: ptr("again")}); !errors.Is(err, settings.ErrRuleExists) {
		t.Errorf("error = %v, want ErrRuleExists", err)
	}
	if got := current(t, s).Rules(); len(got) != 1 || got[0].Note != nil {
		t.Errorf("rules = %+v", got)
	}
}

func ruleDeleted(t *testing.T, s settings.Store) {
	ctx := t.Context()
	r, _ := s.AddRule(ctx, store.AccessRule{List: "allow", Kind: "user", Value: "@a:example.com"})
	if ok, err := s.DeleteRule(ctx, r.ID); err != nil || !ok {
		t.Fatalf("delete = %v, %v", ok, err)
	}
	if ok, err := s.DeleteRule(ctx, r.ID); err != nil || ok {
		t.Errorf("second delete = %v, %v, want false", ok, err)
	}
	if len(current(t, s).Rules()) != 0 {
		t.Error("the rule is still there")
	}
}

func rulePreamble(t *testing.T, s settings.Store) {
	ctx := t.Context()
	r, _ := s.AddRule(ctx, store.AccessRule{List: "allow", Kind: "user", Value: "@a:example.com"})
	if ok, err := s.SetRulePreamble(ctx, r.ID, ptr("Hello {{.Sender}}")); err != nil || !ok {
		t.Fatalf("set = %v, %v", ok, err)
	}
	if got := current(t, s).Rules()[0].Preamble; got == nil || *got != "Hello {{.Sender}}" {
		t.Errorf("preamble = %v", got)
	}
	if ok, err := s.SetRulePreamble(ctx, r.ID, nil); err != nil || !ok {
		t.Fatalf("remove = %v, %v", ok, err)
	}
	if got := current(t, s).Rules()[0].Preamble; got != nil {
		t.Errorf("preamble = %q, want none", *got)
	}
	if ok, err := s.SetRulePreamble(ctx, r.ID+100, ptr("x")); err != nil || ok {
		t.Errorf("set on a rule that does not exist = %v, %v", ok, err)
	}
}

func connectorPatched(t *testing.T, s settings.Store) {
	ctx := t.Context()
	if err := s.PatchConnector(ctx, settings.ConnectorPatch{DefaultAgent: store.Put("ns/one"), Preamble: store.Put("Hi")}); err != nil {
		t.Fatal(err)
	}
	if err := s.PatchConnector(ctx, settings.ConnectorPatch{Preamble: store.Put("")}); err != nil {
		t.Fatal(err)
	}
	c := current(t, s).Connector()
	if c.DefaultAgent != "ns/one" || c.Preamble != "" {
		t.Errorf("connector = %+v, want the agent kept and the preamble cleared", c)
	}
	if err := s.PatchConnector(ctx, settings.ConnectorPatch{DefaultAgent: store.Put("")}); err != nil {
		t.Fatal(err)
	}
	if c := current(t, s).Connector(); c.DefaultAgent != "" {
		t.Errorf("default agent = %q", c.DefaultAgent)
	}
}

func agentRights(t *testing.T, s settings.Store) {
	ctx := t.Context()
	if err := s.SetAgentRight(ctx, "ns/one", true); err != nil {
		t.Fatal(err)
	}
	if err := s.SetAgentRight(ctx, "ns/two", false); err != nil {
		t.Fatal(err)
	}
	snap := current(t, s)
	if !snap.AgentMayRequestRooms("ns/one") || snap.AgentMayRequestRooms("ns/two") || snap.AgentMayRequestRooms("ns/three") {
		t.Errorf("rights = %v", snap.AgentRights())
	}
	if got := snap.AgentRights(); len(got) != 2 || !got["ns/one"] || got["ns/two"] {
		t.Errorf("AgentRights = %v", got)
	}
	_ = s.SetAgentRight(ctx, "ns/one", false)
	if current(t, s).AgentMayRequestRooms("ns/one") {
		t.Error("the right was not taken away")
	}
}

func effectiveAgent(t *testing.T, s settings.Store) {
	ctx := t.Context()
	_ = s.PatchConnector(ctx, settings.ConnectorPatch{DefaultAgent: store.Put("ns/default")})
	if a, ok := current(t, s).EffectiveAgent(roomA); !ok || a != "ns/default" {
		t.Errorf("without a room agent: %q, %v", a, ok)
	}
	_ = s.PatchRoom(ctx, roomA, store.RoomSettingsPatch{Agent: store.Put("ns/own")}, nil)
	if a, ok := current(t, s).EffectiveAgent(roomA); !ok || a != "ns/own" {
		t.Errorf("with a room agent: %q, %v", a, ok)
	}
	_ = s.PatchRoom(ctx, roomA, store.RoomSettingsPatch{Agent: store.Put("broken")}, nil)
	if a, ok := current(t, s).EffectiveAgent(roomA); ok || a != "" {
		t.Errorf("a name that is no namespace/name: %q, %v, want none", a, ok)
	}
}
