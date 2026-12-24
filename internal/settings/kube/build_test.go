package kube

import (
	"errors"
	"slices"
	"strconv"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/szymonrychu/any-agents-matrix-connector/api/v1alpha1"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
)

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func objMeta(name, uid string, age time.Duration, generation int64) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: name, UID: types.UID(uid), Generation: generation, CreationTimestamp: metav1.NewTime(t0.Add(age))}
}

func room(name, uid string, age time.Duration, roomID string) v1alpha1.MatrixRoom {
	return v1alpha1.MatrixRoom{ObjectMeta: objMeta(name, uid, age, 3), Spec: v1alpha1.MatrixRoomSpec{RoomID: roomID}}
}

func rule(name, uid string, age time.Duration, list v1alpha1.Policy, kind v1alpha1.RuleKind, value string) v1alpha1.MatrixAccessRule {
	return v1alpha1.MatrixAccessRule{ObjectMeta: objMeta(name, uid, age, 1), Spec: v1alpha1.MatrixAccessRuleSpec{List: list, Kind: kind, Value: value}}
}

func numbering(uid string) (int64, error) {
	n, err := strconv.ParseInt(uid[len("uid-"):], 10, 64)
	return n, err
}

func run(t *testing.T, in input) output {
	t.Helper()
	if in.instance == "" {
		in.instance = "any-agents-matrix-connector"
	}
	if in.base.Limits == (settings.Limits{}) {
		in.base = settings.DefaultValues()
	}
	if in.number == nil {
		in.number = numbering
	}
	return build(in)
}

func i32(v int32) *int32 { return &v }

func reasons(out output) []string {
	var r []string
	for _, f := range out.findings {
		r = append(r, string(f.Object.Kind)+"/"+f.Object.Name+":"+f.Reason+":"+f.Group)
	}
	return r
}

func TestBuild_NoObjectsGiveTheBaseValues(t *testing.T) {
	out := run(t, input{})
	snap := settings.NewSnapshot(out.data)
	if snap.Connector().Values != settings.DefaultValues() || len(snap.Rules()) != 0 || snap.RoomVersion("!a:example.com") != "0" {
		t.Errorf("connector = %+v", snap.Connector())
	}
	if len(out.findings) != 0 {
		t.Errorf("findings = %v", reasons(out))
	}
}

func TestBuild_ConnectorSetsValuesOverTheBaseAndLeavesTheRest(t *testing.T) {
	c := v1alpha1.MatrixConnector{ObjectMeta: objMeta("any-agents-matrix-connector", "uid-90", 0, 4), Spec: v1alpha1.MatrixConnectorSpec{
		DefaultAgent: &v1alpha1.AgentRef{Namespace: "kagent", Name: "chat"}, Preamble: "Hello {{.Sender}}",
		DefaultPolicy: v1alpha1.PolicyAllow, GroupTrigger: v1alpha1.TriggerAll, OwnerRoomID: "!owner:example.com",
		Agents: []v1alpha1.AgentSpec{
			{AgentRef: v1alpha1.AgentRef{Namespace: "kagent", Name: "a"}, MayRequestRooms: true, RunTimeout: &metav1.Duration{Duration: 4 * time.Hour}},
			{AgentRef: v1alpha1.AgentRef{Namespace: "kagent", Name: "b"}},
		},
		Turns: &v1alpha1.TurnsSpec{MaxNewSessions: i32(5), RunTimeout: &metav1.Duration{Duration: time.Hour}},
	}}
	base := settings.DefaultValues()
	base.Limits.Turns.MaxQueuedPerRoom = 7
	out := run(t, input{base: base, connectors: []v1alpha1.MatrixConnector{c}})
	snap := settings.NewSnapshot(out.data)
	got := snap.Connector()
	if got.DefaultAgent != "kagent/chat" || got.Preamble != "Hello {{.Sender}}" || got.DefaultPolicy != "allow" || got.GroupTrigger != "all" || got.OwnerRoom != "!owner:example.com" {
		t.Errorf("connector = %+v", got)
	}
	if got.Limits.Turns.MaxNewSessions != 5 || got.Limits.Turns.RunTimeout != time.Hour || got.Limits.Turns.MaxQueuedPerRoom != 7 || got.Limits.Agent != settings.DefaultLimits().Agent {
		t.Errorf("limits = %+v", got.Limits)
	}
	if !snap.AgentMayRequestRooms("kagent/a") || snap.AgentMayRequestRooms("kagent/b") || len(snap.AgentRights()) != 2 {
		t.Errorf("rights = %v", snap.AgentRights())
	}
	if d := snap.RunTimeout("!x:example.com", "kagent/a"); d != 4*time.Hour {
		t.Errorf("agent time limit = %s", d)
	}
	if d := snap.RunTimeout("!x:example.com", "kagent/b"); d != time.Hour {
		t.Errorf("connector time limit = %s", d)
	}
	if out.generations[ObjectRef{KindConnector, "any-agents-matrix-connector", "uid-90"}] != 4 {
		t.Errorf("generations = %v", out.generations)
	}
}

func TestBuild_OnlyTheInstanceCounts(t *testing.T) {
	used := v1alpha1.MatrixConnector{ObjectMeta: objMeta("any-agents-matrix-connector", "uid-1", 0, 1), Spec: v1alpha1.MatrixConnectorSpec{OwnerRoomID: "!used:example.com"}}
	other := v1alpha1.MatrixConnector{ObjectMeta: objMeta("another", "uid-2", 0, 1), Spec: v1alpha1.MatrixConnectorSpec{OwnerRoomID: "!other:example.com"}}
	out := run(t, input{connectors: []v1alpha1.MatrixConnector{other, used}})
	if got := out.data.Connector.OwnerRoom; got != "!used:example.com" {
		t.Errorf("owner room = %q", got)
	}
	if got := reasons(out); !slices.Equal(got, []string{"MatrixConnector/another:NotUsed:"}) {
		t.Errorf("findings = %v", got)
	}
}

func TestBuild_UnknownValuesNeverWidenAccess(t *testing.T) {
	c := v1alpha1.MatrixConnector{ObjectMeta: objMeta("any-agents-matrix-connector", "uid-1", 0, 1), Spec: v1alpha1.MatrixConnectorSpec{
		DefaultPolicy: "Quarantine", GroupTrigger: "Sometimes"}}
	r := room("r", "uid-2", 0, "!a:example.com")
	r.Spec.Trigger = "Whenever"
	rules := []v1alpha1.MatrixAccessRule{
		rule("l", "uid-3", 0, "Quarantine", v1alpha1.RuleKindUser, "@a:example.com"),
		rule("k", "uid-4", 0, v1alpha1.PolicyAllow, "Phone", "123"),
	}
	base := settings.DefaultValues()
	base.DefaultPolicy, base.GroupTrigger = "allow", "all"
	out := run(t, input{base: base, connectors: []v1alpha1.MatrixConnector{c}, rooms: []v1alpha1.MatrixRoom{r}, rules: rules})
	snap := settings.NewSnapshot(out.data)
	if p, g := snap.Connector().DefaultPolicy, snap.Connector().GroupTrigger; p != "deny" || g != "mention" {
		t.Errorf("policy %q, trigger %q, want deny and mention", p, g)
	}
	if tr := snap.Room("!a:example.com").Trigger; tr == nil || *tr != "mention" {
		t.Errorf("room trigger = %v, want mention", tr)
	}
	for _, got := range snap.Rules() {
		switch got.Value {
		case "@a:example.com":
			if got.List != "deny" || got.Kind != "user" {
				t.Errorf("rule of an unknown list = %+v, want a deny rule", got)
			}
		case "123":
			if got.List != "allow" || got.Kind == "facebook" || got.Kind == "user" || got.Kind == "room" || got.Kind == "alias" || got.Kind == "display_name" {
				t.Errorf("rule of an unknown kind = %+v, want one that no subject matches", got)
			}
		}
	}
}

func TestBuild_TwoRoomsForOneRoomIDTheOlderCounts(t *testing.T) {
	tests := []struct {
		name         string
		a, b         v1alpha1.MatrixRoom
		wantVersion  string
		wantDuplicat string
	}{
		{"by creation time", room("zzz", "uid-1", 0, "!a:example.com"), room("aaa", "uid-2", time.Minute, "!a:example.com"), "uid-1-3", "aaa"},
		{"by name when created together", room("bbb", "uid-1", 0, "!a:example.com"), room("aaa", "uid-2", 0, "!a:example.com"), "uid-2-3", "bbb"},
	}
	for _, tc := range tests {
		for _, order := range [][]v1alpha1.MatrixRoom{{tc.a, tc.b}, {tc.b, tc.a}} {
			out := run(t, input{rooms: order})
			snap := settings.NewSnapshot(out.data)
			if v := snap.RoomVersion("!a:example.com"); v != tc.wantVersion {
				t.Errorf("%s: version = %q, want %q", tc.name, v, tc.wantVersion)
			}
			if got := reasons(out); !slices.Equal(got, []string{"MatrixRoom/" + tc.wantDuplicat + ":Duplicate:"}) {
				t.Errorf("%s: findings = %v", tc.name, got)
			}
		}
	}
}

func TestBuild_TwoRulesForOneListKindValueTheOlderCounts(t *testing.T) {
	newer := rule("a-newer", "uid-5", time.Minute, v1alpha1.PolicyDeny, v1alpha1.RuleKindRoom, "!a:example.com")
	older := rule("z-older", "uid-6", 0, v1alpha1.PolicyDeny, v1alpha1.RuleKindRoom, "!a:example.com")
	other := rule("other", "uid-7", 0, v1alpha1.PolicyAllow, v1alpha1.RuleKindRoom, "!a:example.com")
	out := run(t, input{rules: []v1alpha1.MatrixAccessRule{newer, older, other}})
	rules := settings.NewSnapshot(out.data).Rules()
	if len(rules) != 2 || rules[0].ID != 6 || rules[1].ID != 7 {
		t.Fatalf("rules = %+v, want the numbers 6 and 7", rules)
	}
	if got := reasons(out); !slices.Equal(got, []string{"MatrixAccessRule/a-newer:Duplicate:"}) {
		t.Errorf("findings = %v", got)
	}
	if out.rules[6].Name != "z-older" {
		t.Errorf("rules = %v", out.rules)
	}
}

func TestBuild_APreambleThatDoesNotRenderFallsBackAndTheRestGoesOn(t *testing.T) {
	c := v1alpha1.MatrixConnector{ObjectMeta: objMeta("any-agents-matrix-connector", "uid-1", 0, 1), Spec: v1alpha1.MatrixConnectorSpec{
		Preamble: "{{.Nope}}", OwnerRoomID: "!o:example.com"}}
	bad := rule("bad", "uid-2", 0, v1alpha1.PolicyAllow, v1alpha1.RuleKindUser, "@a:example.com")
	bad.Spec.Preamble = "{{ broken"
	bad.Spec.Note = "kept"
	good := rule("good", "uid-3", 0, v1alpha1.PolicyAllow, v1alpha1.RuleKindUser, "@b:example.com")
	good.Spec.Preamble = "Hi {{.Sender}}"
	out := run(t, input{connectors: []v1alpha1.MatrixConnector{c}, rules: []v1alpha1.MatrixAccessRule{bad, good}})
	snap := settings.NewSnapshot(out.data)
	if snap.Connector().Preamble != "" || snap.Connector().OwnerRoom != "!o:example.com" {
		t.Errorf("connector = %+v", snap.Connector())
	}
	rules := snap.Rules()
	if len(rules) != 2 || rules[0].Preamble != nil || rules[0].Note == nil || *rules[0].Note != "kept" || rules[1].Preamble == nil || *rules[1].Preamble != "Hi {{.Sender}}" {
		t.Errorf("rules = %+v", rules)
	}
	want := []string{"MatrixAccessRule/bad:PreambleInvalid:", "MatrixConnector/any-agents-matrix-connector:PreambleInvalid:"}
	if got := reasons(out); !slices.Equal(got, want) {
		t.Errorf("findings = %v, want %v", got, want)
	}
}

func TestBuild_LimitsThatContradictGetTheBuiltInValuesOfTheirGroupOnly(t *testing.T) {
	c := v1alpha1.MatrixConnector{ObjectMeta: objMeta("any-agents-matrix-connector", "uid-1", 0, 1), Spec: v1alpha1.MatrixConnectorSpec{
		Notes:   &v1alpha1.NotesSpec{MaxChars: i32(500), SectionMaxChars: i32(900)},
		Turns:   &v1alpha1.TurnsSpec{MaxNewSessions: i32(9)},
		History: &v1alpha1.HistorySpec{RetentionDays: i32(0)},
	}}
	base := settings.DefaultValues()
	base.Limits.Notes = settings.NotesLimits{MaxChars: 777, SectionMaxChars: 111}
	out := run(t, input{base: base, connectors: []v1alpha1.MatrixConnector{c}})
	l := out.data.Connector.Limits
	if l.Notes != settings.DefaultLimits().Notes || l.History != settings.DefaultLimits().History {
		t.Errorf("notes %+v history %+v, want the built-in values", l.Notes, l.History)
	}
	if l.Turns.MaxNewSessions != 9 {
		t.Errorf("a group that is fine was changed: %+v", l.Turns)
	}
	want := []string{"MatrixConnector/any-agents-matrix-connector:LimitsInvalid:history", "MatrixConnector/any-agents-matrix-connector:LimitsInvalid:notes"}
	if got := reasons(out); !slices.Equal(got, want) {
		t.Errorf("findings = %v", got)
	}
}

func TestBuild_ATimeLimitOutOfRangeIsLeftOut(t *testing.T) {
	c := v1alpha1.MatrixConnector{ObjectMeta: objMeta("any-agents-matrix-connector", "uid-1", 0, 1), Spec: v1alpha1.MatrixConnectorSpec{
		Agents: []v1alpha1.AgentSpec{{AgentRef: v1alpha1.AgentRef{Namespace: "ns", Name: "a"}, RunTimeout: &metav1.Duration{Duration: 48 * time.Hour}}}}}
	r := room("r", "uid-2", 0, "!a:example.com")
	r.Spec.RunTimeout = &metav1.Duration{Duration: time.Second}
	out := run(t, input{connectors: []v1alpha1.MatrixConnector{c}, rooms: []v1alpha1.MatrixRoom{r}})
	snap := settings.NewSnapshot(out.data)
	if d := snap.RunTimeout("!a:example.com", "ns/a"); d != settings.DefaultLimits().Turns.RunTimeout {
		t.Errorf("limit = %s, want the connector's", d)
	}
	if len(out.findings) != 2 {
		t.Errorf("findings = %v", reasons(out))
	}
}

func TestBuild_ARoomHasItsFieldsAndTheVersionOfItsObject(t *testing.T) {
	r := room("r", "uid-2", 0, "!a:example.com")
	r.Spec = v1alpha1.MatrixRoomSpec{RoomID: "!a:example.com", AgentRef: &v1alpha1.AgentRef{Namespace: "ns", Name: "own"}, Trigger: v1alpha1.TriggerAll,
		Paused: true, AgentsMayInitiate: true, AgentsMaySendFiles: true, AnonymizeNames: true, AgentAliases: []string{"bot"},
		RunTimeout: &metav1.Duration{Duration: 2 * time.Hour}}
	out := run(t, input{rooms: []v1alpha1.MatrixRoom{r}})
	snap := settings.NewSnapshot(out.data)
	got := snap.Room("!a:example.com")
	if got.Agent == nil || *got.Agent != "ns/own" || got.Trigger == nil || *got.Trigger != "all" || !got.Paused || !got.AgentsMayInitiate || !got.AgentsMaySendFiles ||
		!got.AnonymizeNames || !slices.Equal(got.AgentAliases, []string{"bot"}) {
		t.Errorf("room = %+v", got)
	}
	if v := snap.RoomVersion("!a:example.com"); v != "uid-2-3" {
		t.Errorf("version = %q, want <uid>-<generation>", v)
	}
	if d := snap.RunTimeout("!a:example.com", ""); d != 2*time.Hour {
		t.Errorf("limit = %s", d)
	}
}

// A rule whose number cannot be given is built without one and still counts: the number names a
// rule, it never decides about access.
func TestBuild_ARuleWithoutANumberStillCounts(t *testing.T) {
	errDB := errors.New("database away")
	in := input{instance: "x", base: settings.DefaultValues(), number: func(uid string) (int64, error) {
		if uid == "uid-2" {
			return 0, errDB
		}
		return numbering(uid)
	}, rules: []v1alpha1.MatrixAccessRule{
		rule("r1", "uid-1", 0, v1alpha1.PolicyAllow, v1alpha1.RuleKindUser, "@a:example.com"),
		rule("r2", "uid-2", 0, v1alpha1.PolicyDeny, v1alpha1.RuleKindUser, "@b:example.com"),
	}}
	out := build(in)
	rules := settings.NewSnapshot(out.data).Rules()
	if len(rules) != 2 || rules[0].ID != 1 || rules[1].ID != 0 || rules[1].List != "deny" || out.unnumbered != 1 {
		t.Errorf("rules = %+v, unnumbered %d", rules, out.unnumbered)
	}
	if _, ok := out.rules[0]; ok {
		t.Error("the rule without a number is indexed under 0")
	}
}

func TestBuild_AnAllowRuleBeingDeletedDoesNotCountButADenyRuleDoes(t *testing.T) {
	now := metav1.NewTime(t0)
	allow := rule("a", "uid-1", 0, v1alpha1.PolicyAllow, v1alpha1.RuleKindUser, "@a:example.com")
	deny := rule("d", "uid-2", 0, v1alpha1.PolicyDeny, v1alpha1.RuleKindUser, "@b:example.com")
	allow.DeletionTimestamp, deny.DeletionTimestamp = &now, &now
	out := run(t, input{rules: []v1alpha1.MatrixAccessRule{allow, deny}})
	rules := settings.NewSnapshot(out.data).Rules()
	if len(rules) != 1 || rules[0].List != "deny" {
		t.Errorf("rules = %+v", rules)
	}
	if _, ok := out.generations[ObjectRef{KindRule, "a", "uid-1"}]; ok {
		t.Error("a rule that is being deleted counts as seen: a writer would wait for it to go")
	}
}
