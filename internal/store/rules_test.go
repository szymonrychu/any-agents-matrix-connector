package store_test

import (
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store/storetest"
)

func str(s string) *string { return &s }

func addedRule(t *testing.T, db store.DB, list, kind, value string, note *string) store.AccessRule {
	t.Helper()
	r, err := store.AddRule(t.Context(), db, store.AccessRule{List: list, Kind: kind, Value: value, Note: note})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestRules_AddAndList(t *testing.T) {
	db := storetest.New(t)
	first := addedRule(t, db, "allow", "user", "@facebook_1:example.com", str("alice"))
	second := addedRule(t, db, "deny", "display_name", "Spam Bot", nil)
	if second.ID <= first.ID || first.CreatedAt.IsZero() {
		t.Errorf("ids and times: %+v %+v", first, second)
	}
	rules, err := store.Rules(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	if len(rules) != 2 || rules[0].ID != first.ID || rules[1].ID != second.ID {
		t.Fatalf("rules %+v", rules)
	}
	if rules[0].Note == nil || *rules[0].Note != "alice" || rules[1].Note != nil {
		t.Errorf("notes %v %v", rules[0].Note, rules[1].Note)
	}
	if rules[0].List != "allow" || rules[0].Kind != "user" || rules[0].Value != "@facebook_1:example.com" {
		t.Errorf("fields %+v", rules[0])
	}
}

func TestRules_AddInATransactionIsSeenThere(t *testing.T) {
	db := storetest.New(t)
	inTx(t, db, func(tx pgx.Tx) error {
		addedRule(t, tx, "allow", "room", "!r:example.com", nil)
		rules, err := store.Rules(t.Context(), tx)
		if err != nil || len(rules) != 1 {
			t.Errorf("%v %v", rules, err)
		}
		return nil
	})
}

func TestRules_DuplicateAndInvalid(t *testing.T) {
	db := storetest.New(t)
	addedRule(t, db, "allow", "user", "@a:example.com", nil)
	if _, err := store.AddRule(t.Context(), db, store.AccessRule{List: "allow", Kind: "user", Value: "@a:example.com", Note: str("again")}); !errors.Is(err, store.ErrRuleExists) {
		t.Errorf("duplicate: %v", err)
	}
	// An allow rule for a display name is refused by the database too.
	if _, err := store.AddRule(t.Context(), db, store.AccessRule{List: "allow", Kind: "display_name", Value: "Eve"}); err == nil {
		t.Error("allow display_name")
	}
	for _, r := range []store.AccessRule{{List: "permit", Kind: "user", Value: "@a:example.com"}, {List: "allow", Kind: "regex", Value: "x"}, {List: "allow", Kind: "user", Value: ""}} {
		if _, err := store.AddRule(t.Context(), db, r); err == nil {
			t.Errorf("accepted %+v", r)
		}
	}
	rules, _ := store.Rules(t.Context(), db)
	if len(rules) != 1 {
		t.Errorf("%d rules", len(rules))
	}
}

func TestRules_DuplicateInATransactionLeavesItUsable(t *testing.T) {
	db := storetest.New(t)
	addedRule(t, db, "deny", "room", "!r:example.com", nil)
	inTx(t, db, func(tx pgx.Tx) error {
		if _, err := store.AddRule(t.Context(), tx, store.AccessRule{List: "deny", Kind: "room", Value: "!r:example.com"}); !errors.Is(err, store.ErrRuleExists) {
			t.Errorf("%v", err)
		}
		addedRule(t, tx, "deny", "room", "!s:example.com", nil)
		return nil
	})
}

func TestRules_Delete(t *testing.T) {
	db := storetest.New(t)
	r := addedRule(t, db, "deny", "room", "!r:example.com", nil)
	if got, err := store.DeleteRule(t.Context(), db, r.ID); err != nil || !got {
		t.Errorf("first delete: %v %v", got, err)
	}
	for _, id := range []int64{r.ID, 987654} {
		if got, err := store.DeleteRule(t.Context(), db, id); err != nil || got {
			t.Errorf("delete of %d: %v %v", id, got, err)
		}
	}
	if rules, _ := store.Rules(t.Context(), db); len(rules) != 0 {
		t.Errorf("%v", rules)
	}
}

func TestRules_Preamble(t *testing.T) {
	db := storetest.New(t)
	r := addedRule(t, db, "allow", "user", "@a:example.com", nil)
	if ok, err := store.SetRulePreamble(t.Context(), db, r.ID, str("trusted")); err != nil || !ok {
		t.Fatalf("%v %v", ok, err)
	}
	rules, _ := store.Rules(t.Context(), db)
	if rules[0].Preamble == nil || *rules[0].Preamble != "trusted" {
		t.Errorf("%v", rules[0].Preamble)
	}
	if ok, err := store.SetRulePreamble(t.Context(), db, r.ID, nil); err != nil || !ok {
		t.Fatalf("%v %v", ok, err)
	}
	if rules, _ = store.Rules(t.Context(), db); rules[0].Preamble != nil {
		t.Error("removed")
	}
	if ok, err := store.SetRulePreamble(t.Context(), db, 987654, str("x")); err != nil || ok {
		t.Errorf("unknown rule: %v %v", ok, err)
	}
}

func roomSettings(t *testing.T, db store.DB, room string) store.RoomSettings {
	t.Helper()
	rs, err := store.RoomSettingsFor(t.Context(), db, room)
	if err != nil {
		t.Fatal(err)
	}
	return rs
}

func patchRoom(t *testing.T, db store.DB, room string, p store.RoomSettingsPatch) store.RoomSettings {
	t.Helper()
	rs, err := store.SetRoomSettings(t.Context(), db, room, p)
	if err != nil {
		t.Fatal(err)
	}
	if got := roomSettings(t, db, room); !reflect.DeepEqual(got, rs) {
		t.Errorf("returned %+v, stored %+v", rs, got)
	}
	return rs
}

func TestRoomSettings_DefaultsWithoutARow(t *testing.T) {
	db := storetest.New(t)
	rs := roomSettings(t, db, "!r:example.com")
	if rs.RoomID != "!r:example.com" || rs.Agent != nil || rs.Trigger != nil || rs.AgentsMayInitiate || rs.AgentsMaySendFiles ||
		rs.AnonymizeNames || rs.Paused || len(rs.AgentAliases) != 0 {
		t.Errorf("%+v", rs)
	}
	if n := scalar[int](t, db, "SELECT count(*) FROM room_settings"); n != 0 {
		t.Errorf("reading stores nothing: %d", n)
	}
}

func TestRoomSettings_AgentAndTriggerSetKeepClear(t *testing.T) {
	db := storetest.New(t)
	const r = "!r:example.com"
	saved := patchRoom(t, db, r, store.RoomSettingsPatch{Agent: store.Put("kagent/helper"), Trigger: store.Put("mention")})
	if saved.Agent == nil || *saved.Agent != "kagent/helper" || saved.Trigger == nil || *saved.Trigger != "mention" {
		t.Errorf("%+v", saved)
	}
	kept := patchRoom(t, db, r, store.RoomSettingsPatch{AnonymizeNames: store.Put(true)})
	if kept.Agent == nil || kept.Trigger == nil || !kept.AnonymizeNames {
		t.Errorf("not named, so kept: %+v", kept)
	}
	cleared := patchRoom(t, db, r, store.RoomSettingsPatch{Agent: store.Put(""), Trigger: store.Put("")})
	if cleared.Agent != nil || cleared.Trigger != nil || !cleared.AnonymizeNames {
		t.Errorf("%+v", cleared)
	}
	if _, err := store.SetRoomSettings(t.Context(), db, r, store.RoomSettingsPatch{Trigger: store.Put("sometimes")}); err == nil {
		t.Error("the database refuses an unknown trigger")
	}
}

func TestRoomSettings_FlagsKeptUnlessNamed(t *testing.T) {
	db := storetest.New(t)
	const r = "!r:example.com"
	fresh := patchRoom(t, db, r, store.RoomSettingsPatch{Trigger: store.Put("all")})
	if fresh.AgentsMayInitiate || fresh.AgentsMaySendFiles || fresh.AnonymizeNames || fresh.Paused {
		t.Errorf("a new row has no flag on: %+v", fresh)
	}
	on := patchRoom(t, db, r, store.RoomSettingsPatch{
		AgentsMayInitiate: store.Put(true), AgentsMaySendFiles: store.Put(true), AnonymizeNames: store.Put(true), Paused: store.Put(true),
	})
	if !on.AgentsMayInitiate || !on.AgentsMaySendFiles || !on.AnonymizeNames || !on.Paused {
		t.Errorf("%+v", on)
	}
	kept := patchRoom(t, db, r, store.RoomSettingsPatch{Trigger: store.Put("mention")})
	if !kept.AgentsMayInitiate || !kept.AgentsMaySendFiles || !kept.AnonymizeNames || !kept.Paused {
		t.Errorf("a save that names no flag never changes one: %+v", kept)
	}
	off := patchRoom(t, db, r, store.RoomSettingsPatch{Paused: store.Put(false), AgentsMaySendFiles: store.Put(false)})
	if off.Paused || off.AgentsMaySendFiles || !off.AgentsMayInitiate || !off.AnonymizeNames {
		t.Errorf("%+v", off)
	}
	created := patchRoom(t, db, "!new:example.com", store.RoomSettingsPatch{AnonymizeNames: store.Put(true)})
	if !created.AnonymizeNames || created.AgentsMayInitiate || created.Paused {
		t.Errorf("%+v", created)
	}
}

func TestRoomSettings_AliasesRoundTrip(t *testing.T) {
	db := storetest.New(t)
	const r = "!r:example.com"
	if fresh := patchRoom(t, db, r, store.RoomSettingsPatch{}); len(fresh.AgentAliases) != 0 || fresh.AgentAliases == nil {
		t.Errorf("an empty list, not nil: %#v", fresh.AgentAliases)
	}
	stored := patchRoom(t, db, r, store.RoomSettingsPatch{AgentAliases: store.Put([]string{"bot", "Agent"})})
	if !slices.Equal(stored.AgentAliases, []string{"bot", "Agent"}) {
		t.Errorf("%v", stored.AgentAliases)
	}
	kept := patchRoom(t, db, r, store.RoomSettingsPatch{Trigger: store.Put("all")})
	if !slices.Equal(kept.AgentAliases, []string{"bot", "Agent"}) {
		t.Errorf("not named, so kept: %v", kept.AgentAliases)
	}
	cleared := patchRoom(t, db, r, store.RoomSettingsPatch{AgentAliases: store.Put([]string(nil))})
	if len(cleared.AgentAliases) != 0 {
		t.Errorf("%v", cleared.AgentAliases)
	}
	// A new row that does not name aliases has none, a new row that names them has them.
	if n := patchRoom(t, db, "!n:example.com", store.RoomSettingsPatch{AgentAliases: store.Put([]string{"x"})}); !slices.Equal(n.AgentAliases, []string{"x"}) {
		t.Errorf("%v", n.AgentAliases)
	}
}

func TestSettings_DefaultAgentAndPreamble(t *testing.T) {
	db := storetest.New(t)
	s, err := store.GetSettings(t.Context(), db)
	if err != nil || s.DefaultAgent != nil || s.Preamble != nil {
		t.Fatalf("%+v %v", s, err)
	}
	s, err = store.SetSettings(t.Context(), db, store.SettingsPatch{DefaultAgent: store.Put("kagent/helper")})
	if err != nil || s.DefaultAgent == nil || *s.DefaultAgent != "kagent/helper" || s.Preamble != nil {
		t.Fatalf("%+v %v", s, err)
	}
	s, err = store.SetSettings(t.Context(), db, store.SettingsPatch{Preamble: store.Put("Be brief.")})
	if err != nil || s.DefaultAgent == nil || s.Preamble == nil || *s.Preamble != "Be brief." {
		t.Fatalf("the agent is kept: %+v %v", s, err)
	}
	if got, _ := store.GetSettings(t.Context(), db); !reflect.DeepEqual(got, s) {
		t.Errorf("%+v %+v", got, s)
	}
	s, err = store.SetSettings(t.Context(), db, store.SettingsPatch{DefaultAgent: store.Put("")})
	if err != nil || s.DefaultAgent != nil || s.Preamble == nil {
		t.Fatalf("%+v %v", s, err)
	}
}

func TestAgentPermission(t *testing.T) {
	db := storetest.New(t)
	const agent = "kagent/helper"
	if may, err := store.AgentPermission(t.Context(), db, agent); err != nil || may {
		t.Fatalf("without a row: %v %v", may, err)
	}
	for _, want := range []bool{true, false, true} {
		if err := store.SetAgentPermission(t.Context(), db, agent, want); err != nil {
			t.Fatal(err)
		}
		if may, err := store.AgentPermission(t.Context(), db, agent); err != nil || may != want {
			t.Errorf("%v: %v %v", want, may, err)
		}
	}
	if may, _ := store.AgentPermission(t.Context(), db, "kagent/other"); may {
		t.Error("only the named agent")
	}
	if n := scalar[int](t, db, "SELECT count(*) FROM agent_permissions"); n != 1 {
		t.Errorf("%d rows", n)
	}
}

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
