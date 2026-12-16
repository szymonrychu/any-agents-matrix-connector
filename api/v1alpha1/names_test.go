package v1alpha1

import (
	"regexp"
	"testing"
)

func TestRoomName(t *testing.T) {
	// sha256 of the room id, first 12 hex digits
	if got, want := RoomName("!abcdefg:example.com"), "room-f2c80050d1b0"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestRuleName(t *testing.T) {
	tests := []struct {
		list  Policy
		kind  RuleKind
		value string
		want  string
	}{
		{PolicyAllow, RuleKindRoom, "!abcdefg:example.com", "allow-room-f2c80050d1b0"},
		{PolicyDeny, RuleKindUser, "@alice:example.com", "deny-user-ce0d34ae202a"},
		{PolicyDeny, RuleKindDisplayName, "@alice:example.com", "deny-displayname-ce0d34ae202a"},
		{PolicyAllow, RuleKindFacebook, "1234567890", "allow-facebook-c775e7b757ed"},
	}
	dns := regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	for _, tt := range tests {
		got := RuleName(tt.list, tt.kind, tt.value)
		if got != tt.want {
			t.Errorf("RuleName(%s, %s, %q) = %q, want %q", tt.list, tt.kind, tt.value, got, tt.want)
		}
		if !dns.MatchString(got) {
			t.Errorf("%q is not a DNS label", got)
		}
	}
}

func TestNamesDependOnTheWholeValue(t *testing.T) {
	if RoomName("!a:example.com") == RoomName("!b:example.com") {
		t.Fatal("two rooms share a name")
	}
	if RuleName(PolicyAllow, RuleKindRoom, "!a:example.com") == RuleName(PolicyDeny, RuleKindRoom, "!a:example.com") {
		t.Fatal("the list is not part of the name")
	}
}
