package kube

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/szymonrychu/kagent-matrix-connector/api/v1alpha1"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
)

func TestRoomSpecOf_ReadsBackAsTheSameRow(t *testing.T) {
	agent, trigger := "kagent/chat", "all"
	for _, row := range []store.RoomSettings{
		{RoomID: "!a:example.com", AgentAliases: []string{}},
		{RoomID: "!b:example.com", Agent: &agent, Trigger: &trigger, AgentsMayInitiate: true, AgentsMaySendFiles: true,
			AnonymizeNames: true, Paused: true, AgentAliases: []string{"bot", "helper"}},
	} {
		spec, err := RoomSpecOf(row)
		if err != nil {
			t.Fatal(err)
		}
		room := v1alpha1.MatrixRoom{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.RoomName(row.RoomID), UID: "u"}, Spec: spec}
		data, _, err := BuildData("x", settings.DefaultValues(), nil, []v1alpha1.MatrixRoom{room}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		got := data.Rooms[row.RoomID]
		got.UpdatedAt = row.UpdatedAt
		if !equalRoom(got, row) {
			t.Errorf("room %s reads back as %+v, want %+v", row.RoomID, got, row)
		}
	}
}

func equalRoom(a, b store.RoomSettings) bool {
	sa, sb := deref(a.Agent), deref(b.Agent)
	ta, tb := deref(a.Trigger), deref(b.Trigger)
	return a.RoomID == b.RoomID && sa == sb && ta == tb && a.AgentsMayInitiate == b.AgentsMayInitiate &&
		a.AgentsMaySendFiles == b.AgentsMaySendFiles && a.AnonymizeNames == b.AnonymizeNames && a.Paused == b.Paused &&
		strings.Join(a.AgentAliases, ",") == strings.Join(b.AgentAliases, ",")
}

func TestRoomSpecOf_RefusesWhatNoObjectCanHold(t *testing.T) {
	bad, trig := "not-an-agent", "sometimes"
	for name, row := range map[string]store.RoomSettings{
		"agent":   {RoomID: "!a", Agent: &bad},
		"trigger": {RoomID: "!a", Trigger: &trig},
	} {
		_, err := RoomSpecOf(row)
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: err = %v, want one that names the field", name, err)
		}
		if err != nil && (strings.Contains(err.Error(), bad) || strings.Contains(err.Error(), trig)) {
			t.Errorf("%s: the error holds the value: %v", name, err)
		}
	}
}

func TestRuleSpecOf_ReadsBackAsTheSameRule(t *testing.T) {
	note, pre := "a note", "Hello {{.Sender}}"
	for _, row := range []store.AccessRule{
		{ID: 7, List: "deny", Kind: "display_name", Value: "Mallory Example"},
		{ID: 9, List: "allow", Kind: "facebook", Value: "123456", Note: &note, Preamble: &pre},
		{ID: 12, List: "allow", Kind: "room", Value: "!r:example.com"},
		{ID: 13, List: "deny", Kind: "alias", Value: "#a:example.com"},
		{ID: 14, List: "allow", Kind: "user", Value: "@a:example.com"},
	} {
		spec, err := RuleSpecOf(row)
		if err != nil {
			t.Fatal(err)
		}
		obj := v1alpha1.MatrixAccessRule{ObjectMeta: metav1.ObjectMeta{Name: "r", UID: "u"}, Spec: spec}
		data, _, err := BuildData("x", settings.DefaultValues(), nil, nil, []v1alpha1.MatrixAccessRule{obj},
			func(string) (int64, error) { return row.ID, nil })
		if err != nil || len(data.Rules) != 1 {
			t.Fatalf("rules = %v, %v", data.Rules, err)
		}
		got := data.Rules[0]
		if got.ID != row.ID || got.List != row.List || got.Kind != row.Kind || got.Value != row.Value ||
			deref(got.Note) != deref(row.Note) || deref(got.Preamble) != deref(row.Preamble) {
			t.Errorf("rule reads back as %+v, want %+v", got, row)
		}
	}
}

func TestRuleSpecOf_RefusesAnUnknownKind(t *testing.T) {
	if _, err := RuleSpecOf(store.AccessRule{List: "allow", Kind: "robot", Value: "x"}); err == nil || strings.Contains(err.Error(), "robot") {
		t.Errorf("err = %v, want one that names the field and not the value", err)
	}
}

func TestAgentRefOf(t *testing.T) {
	ref, err := AgentRefOf("kagent/chat")
	if err != nil || *ref != (v1alpha1.AgentRef{Namespace: "kagent", Name: "chat"}) {
		t.Errorf("AgentRefOf = %v, %v", ref, err)
	}
	if _, err := AgentRefOf("chat"); err == nil {
		t.Error("an agent without a namespace was accepted")
	}
}

func TestFieldManagerIsExported(t *testing.T) {
	if FieldManager != fieldManager {
		t.Errorf("FieldManager = %q", FieldManager)
	}
}
