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

func TestAliasMentioned(t *testing.T) {
	for _, tt := range []struct {
		body  string
		words []string
		want  bool
	}{
		{"BOT, ping", []string{"bot"}, true},
		{"hey @Bot!", []string{"bot"}, true},
		{"(bot)\nhi", []string{"bot"}, true},
		{"hi agent   smith!", []string{"Agent Smith"}, true},
		{"c++ help", []string{"c++"}, true},
		{"ok \U0001F916 go", []string{"\U0001F916"}, true},
		{"\U0001F469\u200d\U0001F4BB, look", []string{"\U0001F469\u200d\U0001F4BB"}, true},
		{"\u0142ukasz, hi", []string{"\u0141ukasz"}, true},
		{"robot", []string{"bot"}, false},
		{"bot_x", []string{"bot"}, false},
		{"Gosiak", []string{"Gosia"}, false},
		{"zolw", []string{"\u017c\u00f3\u0142w"}, false},
		{"bot", nil, false},
	} {
		if got := AliasMentioned(tt.body, tt.words); got != tt.want {
			t.Errorf("%q in %q: %v", tt.words, tt.body, got)
		}
	}
}

func TestForAgent(t *testing.T) {
	mentioned := []string{selfIDs[0]}
	names := []string{"Alice Example Bot"}
	for name, tt := range map[string]struct {
		m     contract.Message
		words []string
		toOwn bool
		want  bool
	}{
		"reply to the bot":            {contract.Message{Body: "why?"}, nil, true, true},
		"a word":                      {contract.Message{Body: "robot, hi"}, []string{"robot"}, false, true},
		"typed account name":          {contract.Message{Body: "@alice example bot hi"}, nil, false, true},
		"real mention, no list":       {contract.Message{Body: "hi", MentionIDs: mentioned}, nil, false, true},
		"real mention, name unlisted": {contract.Message{Body: "hi", MentionIDs: mentioned}, []string{"robot"}, false, false},
		"real mention, name listed":   {contract.Message{Body: "hi", MentionIDs: mentioned}, []string{"bot"}, false, true},
		"account name beside a list":  {contract.Message{Body: "Alice Example Bot"}, []string{"robot"}, false, false},
		"caption":                     {contract.Message{Body: "robot look", Media: &contract.Media{}}, []string{"robot"}, false, true},
		"file without a caption":      {contract.Message{MentionIDs: mentioned, Media: &contract.Media{}}, nil, false, false},
		// A client copies the mentions of the quoted message into a reply; only a link is picked.
		"reply to another, mentions copied":     {contract.Message{Body: "thanks", ReplyTo: "$q", MentionIDs: mentioned}, nil, false, false},
		"the same beside a list the name holds": {contract.Message{Body: "thanks", ReplyTo: "$q", MentionIDs: mentioned}, []string{"bot"}, false, false},
		"reply to another with a picked name": {contract.Message{Body: "thanks", ReplyTo: "$q",
			FormattedBody: `<a href="https://matrix.to/#/` + selfIDs[0] + `">x</a>`}, nil, false, true},
	} {
		if got := ForAgent(tt.m, selfIDs, tt.words, names, tt.toOwn); got != tt.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}
