package configmove_test

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/szymonrychu/kagent-matrix-connector/api/v1alpha1"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings/configmove"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings/kube"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
)

func ruleName(r store.AccessRule) string {
	list := map[string]v1alpha1.Policy{"allow": v1alpha1.PolicyAllow, "deny": v1alpha1.PolicyDeny}[r.List]
	kind := map[string]v1alpha1.RuleKind{"user": v1alpha1.RuleKindUser, "facebook": v1alpha1.RuleKindFacebook, "room": v1alpha1.RuleKindRoom,
		"alias": v1alpha1.RuleKindAlias, "display_name": v1alpha1.RuleKindDisplayName}[r.Kind]
	return v1alpha1.RuleName(list, kind, r.Value)
}

func TestMigrate_Full(t *testing.T) {
	e := newEnv(t)
	s := e.seed()
	e.chart()
	e.mustMigrate(configmove.Mode{})

	rules, rooms := e.count()
	if rules != 5 || rooms != 3 {
		t.Fatalf("objects: %d rules and %d rooms, want 5 and 3", rules, rooms)
	}
	// The number of every rule is its old one, and it is bound to the object that holds the rule.
	for _, r := range []store.AccessRule{s.allowUser, s.allowRoom, s.denyName, s.denyUser, s.allowFB} {
		obj := e.getRule(ruleName(r))
		got, err := store.RuleNumber(t.Context(), e.pool, string(obj.UID))
		if err != nil || got != r.ID {
			t.Errorf("rule %d: the object holds number %d, %v", r.ID, got, err)
		}
		if obj.Spec.Note != deref(r.Note) || obj.Spec.Preamble != deref(r.Preamble) {
			t.Errorf("rule %d: note or preamble differ", r.ID)
		}
		if obj.Annotations[v1alpha1.Group+"/changed-from"] != "migration" {
			t.Errorf("rule %d: annotations = %v", r.ID, obj.Annotations)
		}
	}
	room := e.getRoom(v1alpha1.RoomName("!r1:example.com"))
	if sp := room.Spec; sp.AgentRef == nil || sp.AgentRef.Name != "chat" || sp.Trigger != v1alpha1.TriggerAll || !sp.Paused || !sp.AgentsMayInitiate ||
		!sp.AgentsMaySendFiles || !sp.AnonymizeNames || !slices.Equal(sp.AgentAliases, []string{"bot", "helper"}) {
		t.Errorf("room spec = %+v", sp)
	}
	// What the chart set stays, and what the tables hold is added to it.
	c := e.getConnector().Spec
	if c.DefaultAgent == nil || c.DefaultAgent.Name != "default" || c.Preamble != "Welcome {{.Sender}}" {
		t.Errorf("connector spec = %+v", c)
	}
	if c.Turns == nil || c.Turns.RunTimeout == nil || c.Turns.RunTimeout.Duration != 4*time.Hour {
		t.Errorf("the chart's turns are gone: %+v", c.Turns)
	}
	if len(c.Agents) != 1 || c.Agents[0].Name != "chat" || !c.Agents[0].MayRequestRooms || c.Agents[0].RunTimeout == nil {
		t.Errorf("agents = %+v, want the chart's entry with the right added and no entry for the agent that may not", c.Agents)
	}
	if m := e.mark(); m == nil || m.Version != "0.2.0-test" {
		t.Errorf("mark = %+v", m)
	}
	// The next number is above every number that exists.
	if n, err := store.RuleNumber(t.Context(), e.pool, "uid-new"); err != nil || n <= s.allowFB.ID {
		t.Errorf("next number = %d, %v, want above %d", n, err, s.allowFB.ID)
	}
	// No value is printed.
	for _, secret := range []string{"alice", "Mallory", "@bad", "1234567890", "r1:example.com", "the owner"} {
		if strings.Contains(e.out.String(), secret) {
			t.Errorf("the output holds %q:\n%s", secret, e.out)
		}
	}
	if !strings.Contains(line(e.out.String(), ruleName(s.denyName)), "create") {
		t.Errorf("no create line for the deny rule:\n%s", e.out)
	}
	assertSameSnapshot(t, e)
}

// The snapshot of the cluster objects is the snapshot of the tables: same rules with the same
// numbers, same rooms, same defaults, same rights.
func assertSameSnapshot(t *testing.T, e *env) {
	t.Helper()
	tables, err := settings.OpenTables(t.Context(), e.url, settings.DefaultValues())
	if err != nil {
		t.Fatal(err)
	}
	defer tables.Close()
	want, err := tables.Current(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	st, err := kube.Open(t.Context(), kube.Options{Config: e.c.Config, Namespace: e.c.Namespace, Instance: instance, Pool: e.pool,
		Values: settings.DefaultValues(), RetryMax: 200 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var got *settings.Snapshot
	for deadline := time.Now().Add(20 * time.Second); got == nil; time.Sleep(20 * time.Millisecond) {
		if got, err = st.Current(t.Context()); err != nil {
			got = nil
			if time.Now().After(deadline) {
				t.Fatal(err)
			}
		}
	}
	if w, g := want.Connector(), got.Connector(); w.DefaultAgent != g.DefaultAgent || w.Preamble != g.Preamble {
		t.Errorf("connector: got %q %q, want %q %q", g.DefaultAgent, g.Preamble, w.DefaultAgent, w.Preamble)
	}
	wr, gr := want.Rules(), got.Rules()
	if len(wr) != len(gr) {
		t.Fatalf("rules: %d, want %d", len(gr), len(wr))
	}
	for i := range wr {
		a, b := wr[i], gr[i]
		if a.ID != b.ID || a.List != b.List || a.Kind != b.Kind || a.Value != b.Value || deref(a.Note) != deref(b.Note) || deref(a.Preamble) != deref(b.Preamble) {
			t.Errorf("rule %d differs: got %+v, want %+v", a.ID, b, a)
		}
	}
	rooms, err := store.AllRoomSettings(t.Context(), e.pool)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rooms {
		a, b := want.Room(r.RoomID), got.Room(r.RoomID)
		if a.RoomID != b.RoomID || deref(a.Agent) != deref(b.Agent) || deref(a.Trigger) != deref(b.Trigger) || a.Paused != b.Paused ||
			a.AgentsMayInitiate != b.AgentsMayInitiate || a.AgentsMaySendFiles != b.AgentsMaySendFiles || a.AnonymizeNames != b.AnonymizeNames ||
			!slices.Equal(a.AgentAliases, b.AgentAliases) {
			t.Errorf("room %s differs: got %+v, want %+v", r.RoomID, b, a)
		}
	}
	for agent, may := range want.AgentRights() {
		if may != got.AgentMayRequestRooms(agent) {
			t.Errorf("right of %s: %v, want %v", agent, got.AgentMayRequestRooms(agent), may)
		}
	}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func TestMigrate_AConflictingObjectIsNeverOverwritten(t *testing.T) {
	type tc struct {
		name   string
		make   func(e *env, s seeded)
		object string // the name that the output names
		field  string
		check  func(t *testing.T, e *env)
	}
	roomName := v1alpha1.RoomName("!r1:example.com")
	for _, c := range []tc{
		{"rule with other note", func(e *env, s seeded) {
			e.helm("MatrixAccessRule", ruleName(s.allowUser), map[string]any{"list": "Allow", "kind": "User", "value": "@alice:example.com", "note": "someone else"})
		}, "MatrixAccessRule", "note", func(t *testing.T, e *env) {}},
		{"room paused differently", func(e *env, s seeded) {
			e.helm("MatrixRoom", roomName, map[string]any{"roomID": "!r1:example.com", "paused": false})
		}, "MatrixRoom", "paused", func(t *testing.T, e *env) {}},
		{"connector default agent from git", func(e *env, s seeded) {
			e.helm("MatrixConnector", instance, map[string]any{"defaultAgent": map[string]any{"namespace": "kagent", "name": "from-git"}})
		}, "MatrixConnector", "defaultAgent", func(t *testing.T, e *env) {
			if got := e.getConnector().Spec.DefaultAgent; got == nil || got.Name != "from-git" {
				t.Errorf("default agent = %v, want the one of git", got)
			}
		}},
		{"connector right set false by git", func(e *env, s seeded) {
			e.helm("MatrixConnector", instance, map[string]any{"agents": []any{map[string]any{"namespace": "kagent", "name": "chat", "mayRequestRooms": false}}})
		}, "MatrixConnector", "agents", func(t *testing.T, e *env) {
			if got := e.getConnector().Spec.Agents; len(got) != 1 || got[0].MayRequestRooms {
				t.Errorf("agents = %+v, want the entry of git unchanged", got)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			s := e.seed()
			c.make(e, s)
			rulesBefore, roomsBefore := e.count()
			var before []byte
			switch c.object {
			case "MatrixAccessRule":
				before = mustJSON(t, e.getRule(ruleName(s.allowUser)).Spec)
			case "MatrixRoom":
				before = mustJSON(t, e.getRoom(roomName).Spec)
			}
			err := e.migrate(configmove.Mode{})
			if !errors.Is(err, configmove.ErrStopped) {
				t.Fatalf("err = %v, want ErrStopped\n%s", err, e.out)
			}
			if e.mark() != nil {
				t.Error("the mark is set although the move stopped")
			}
			if c.object != "MatrixConnector" {
				if rules, rooms := e.count(); rules != rulesBefore || rooms != roomsBefore {
					t.Errorf("the move wrote objects (%d rules, %d rooms) although one conflicts; it must stop before it writes", rules, rooms)
				}
			}
			if !strings.Contains(e.out.String(), c.object) || !strings.Contains(e.out.String(), "different") || !strings.Contains(e.out.String(), c.field) {
				t.Errorf("the output does not name the kind, the action and the field %q:\n%s", c.field, e.out)
			}
			for _, secret := range []string{"someone else", "from-git", "alice"} {
				if strings.Contains(e.out.String(), secret) {
					t.Errorf("the output holds the value %q", secret)
				}
			}
			switch c.object {
			case "MatrixAccessRule":
				if string(mustJSON(t, e.getRule(ruleName(s.allowUser)).Spec)) != string(before) {
					t.Error("the rule object was overwritten")
				}
			case "MatrixRoom":
				if string(mustJSON(t, e.getRoom(roomName).Spec)) != string(before) {
					t.Error("the room object was overwritten")
				}
			}
			c.check(t, e)
		})
	}
}

func TestMigrate_TheSequenceEndsAboveEveryNumber(t *testing.T) {
	e := newEnv(t)
	e.chart()
	// Rules that the release before this one added after the schema had its table of numbers.
	var last int64
	for _, v := range []string{"@a:example.com", "@b:example.com", "@c:example.com", "@d:example.com"} {
		last = e.rule("deny", "user", v, nil, nil).ID
	}
	if _, err := store.DeleteRule(t.Context(), e.pool, last); err != nil { // the highest number is a gap
		t.Fatal(err)
	}
	e.mustMigrate(configmove.Mode{})
	n, err := store.RuleNumber(t.Context(), e.pool, "uid-new")
	if err != nil || n <= last {
		t.Errorf("next number = %d, %v, want above %d", n, err, last)
	}
}

// The dry run runs beside 0.1.2: no lock, and the schema of 0.1.2 is enough.
func TestDryRun_OnTheSchemaOf012WhileTheLockIsHeld(t *testing.T) {
	e := newEnv(t)
	e.seed()
	e.chart()
	e.sql("DROP TABLE access_rule_ids, config_migration")
	e.sql("DELETE FROM goose_db_version WHERE version_id IN (3, 4)")
	release := holdLock(t, e)
	defer release()
	e.mustMigrate(configmove.Mode{DryRun: true})
	if rules, rooms := e.count(); rules+rooms != 0 {
		t.Error("a dry run wrote objects")
	}
}
