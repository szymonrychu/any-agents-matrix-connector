package policy_test

import (
	"testing"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	. "github.com/szymonrychu/any-agents-matrix-connector/internal/policy"
)

var selfIDs = []string{"@me:hs.test", "@me-ghost:hs.test"}

func TestMentionsSelf_Structured(t *testing.T) {
	for _, c := range []struct {
		name string
		m    contract.Message
		want bool
	}{
		{"m.mentions", contract.Message{MentionIDs: []string{"@me:hs.test"}}, true},
		{"link", contract.Message{FormattedBody: `<a href="https://matrix.to/#/@me:hs.test">x</a>`}, true},
		{"quoted link", contract.Message{FormattedBody: `<a href="https://matrix.to/#/%40me%3Ahs.test">x</a>`}, true},
		{"someone else in m.mentions", contract.Message{MentionIDs: []string{"@other:hs.test"}}, false},
		{"link to someone else", contract.Message{FormattedBody: `<a href="https://matrix.to/#/@x:hs.test">x</a>`}, false},
		{"link to a longer id", contract.Message{FormattedBody: `<a href="https://matrix.to/#/@me:hs.test.evil.example">x</a>`}, false},
		{"owner tag with the bot's display name", contract.Message{
			Body:          "@Alice Example",
			FormattedBody: `<a href="https://matrix.to/#/@owner-puppet:hs.test">Alice Example</a>`}, false},
		{"reply to the bot", contract.Message{Body: "Nie zesraj sie", MentionIDs: []string{"@me:hs.test"}}, true},
		{"own name in the body", contract.Message{Body: "Assistant said hi"}, false},
		{"empty mention id", contract.Message{MentionIDs: []string{""}}, false},
	} {
		if got := MentionsSelf(c.m, selfIDs); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
	if MentionsSelf(contract.Message{MentionIDs: []string{"@me:hs.test"}}, nil) {
		t.Error("no self ids: nothing is a mention")
	}
}
