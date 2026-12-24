package kube

import (
	"testing"

	"github.com/szymonrychu/any-agents-matrix-connector/api/v1alpha1"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

// Every value of every enum makes the round trip, and the store spelling is lower case.
func TestEnums_RoundTrip(t *testing.T) {
	for _, v := range []v1alpha1.Policy{v1alpha1.PolicyAllow, v1alpha1.PolicyDeny} {
		s, ok := policyToStore(v)
		back, ok2 := policyFromStore(s)
		if !ok || !ok2 || back != v || s != lower(string(v)) {
			t.Errorf("policy %q -> %q (%v) -> %q (%v)", v, s, ok, back, ok2)
		}
	}
	for _, v := range []v1alpha1.Trigger{v1alpha1.TriggerAll, v1alpha1.TriggerMention} {
		s, ok := triggerToStore(v)
		back, ok2 := triggerFromStore(s)
		if !ok || !ok2 || back != v || s != lower(string(v)) {
			t.Errorf("trigger %q -> %q (%v) -> %q (%v)", v, s, ok, back, ok2)
		}
	}
	want := map[v1alpha1.RuleKind]string{
		v1alpha1.RuleKindUser: "user", v1alpha1.RuleKindFacebook: "facebook", v1alpha1.RuleKindRoom: "room",
		v1alpha1.RuleKindAlias: "alias", v1alpha1.RuleKindDisplayName: "display_name",
	}
	for v, w := range want {
		s, ok := kindToStore(v)
		back, ok2 := kindFromStore(s)
		if !ok || !ok2 || back != v || s != w {
			t.Errorf("kind %q -> %q (%v) -> %q (%v), want %q", v, s, ok, back, ok2, w)
		}
	}
}

// A value that this version does not know (a newer CRD, or a hand-made object) never widens access.
func TestEnums_UnknownIsTheSafeSide(t *testing.T) {
	if _, ok := policyToStore("Quarantine"); ok {
		t.Error("an unknown policy was accepted")
	}
	if _, ok := triggerToStore("Sometimes"); ok {
		t.Error("an unknown trigger was accepted")
	}
	if _, ok := kindToStore("Phone"); ok {
		t.Error("an unknown kind was accepted")
	}
	if _, ok := policyFromStore("allowed"); ok {
		t.Error("an unknown stored policy was accepted")
	}
	// What the snapshot gets for them.
	if got := defaultPolicyOf("Quarantine"); got != "deny" {
		t.Errorf("default policy = %q, want deny", got)
	}
	if got := triggerOf("Sometimes"); got != "mention" {
		t.Errorf("trigger = %q, want mention", got)
	}
	if got := listOf("Quarantine"); got != "deny" {
		t.Errorf("list = %q, want deny", got)
	}
	if got := kindOf("Phone"); got == "user" || got == "facebook" || got == "room" || got == "alias" || got == "display_name" {
		t.Errorf("kind = %q: an unknown kind must match nobody", got)
	}
}

func lower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 32
		}
	}
	return string(b)
}

func TestAgents_TextThatIsNoAgentIsStoredAsAReferenceThatNoAgentHas(t *testing.T) {
	if got := agentName(refOf("kagent/chat")); got != "kagent/chat" {
		t.Errorf("round trip = %q", got)
	}
	for _, bad := range []string{"broken", "a/b/c", "/x", "x/", "Upper/case", ""} {
		got := agentName(refOf(bad))
		if _, ok := store.EffectiveAgent(store.RoomSettings{Agent: &got}, store.Settings{}); ok {
			t.Errorf("%q reads back as %q, an agent", bad, got)
		}
	}
}
