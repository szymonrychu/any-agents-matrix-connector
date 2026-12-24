package policy_test

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	. "github.com/szymonrychu/any-agents-matrix-connector/internal/policy"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

var selfIDs = []string{"@me:hs.test", "@me-ghost:hs.test"}

func TestMentionsSelf_Structured(t *testing.T) {
	for _, c := range []struct {
		name string
		m    store.Message
		want bool
	}{
		{"m.mentions", store.Message{MentionIDs: []string{"@me:hs.test"}}, true},
		{"link", store.Message{FormattedBody: `<a href="https://matrix.to/#/@me:hs.test">x</a>`}, true},
		{"quoted link", store.Message{FormattedBody: `<a href="https://matrix.to/#/%40me%3Ahs.test">x</a>`}, true},
		{"someone else in m.mentions", store.Message{MentionIDs: []string{"@other:hs.test"}}, false},
		{"link to someone else", store.Message{FormattedBody: `<a href="https://matrix.to/#/@x:hs.test">x</a>`}, false},
		{"link to a longer id", store.Message{FormattedBody: `<a href="https://matrix.to/#/@me:hs.test.evil.example">x</a>`}, false},
		{"owner tag with the bot's display name", store.Message{
			Body:          "@Alice Example",
			FormattedBody: `<a href="https://matrix.to/#/@owner-puppet:hs.test">Alice Example</a>`}, false},
		{"reply to the bot", store.Message{Body: "Nie zesraj sie", MentionIDs: []string{"@me:hs.test"}}, true},
		{"own name in the body", store.Message{Body: "Assistant said hi"}, false},
		{"empty mention id", store.Message{MentionIDs: []string{""}}, false},
	} {
		if got := MentionsSelf(c.m, selfIDs, nil); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
	if MentionsSelf(store.Message{MentionIDs: []string{"@me:hs.test"}}, nil, nil) {
		t.Error("no self ids: nothing is a mention")
	}
}

func TestAliasMentioned_WholeWord(t *testing.T) {
	for body, want := range map[string]bool{
		"bot ping": true, "@bot ping": true, "BOT, ping": true, "hey @Bot!": true, "(bot)": true,
		"ping bot": true, "bot\nhi": true, "robot": false, "bots": false, "abot": false,
		"bot_x": false, "x_bot": false, "b o t": false,
	} {
		if got := AliasMentioned(body, []string{"bot"}); got != want {
			t.Errorf("%q: %v", body, got)
		}
	}
}

func TestAliasMentioned_MultiWordUnicodeAndLiteral(t *testing.T) {
	for _, c := range []struct {
		body, alias string
		want        bool
	}{
		{"hi agent   smith!", "Agent Smith", true},
		{"agent smithers", "Agent Smith", false},
		{"GOSIA?", "Gosia", true},
		{"Gosiak", "Gosia", false},
		{"zGosia", "Gosia", false},
		{"Zo\u015bka", "Zosia", false},
		{"\u0142ukasz, hi", "\u0141ukasz", true},
		{"c++ help", "c++", true},
		{"c help", "c++", false},
		{"axb", "a.b", false},
		{"a.b", "a.b", true},
		{"botbot bot", "bot", true},
	} {
		if got := AliasMentioned(c.body, []string{c.alias}); got != c.want {
			t.Errorf("%q in %q: %v", c.alias, c.body, got)
		}
	}
}

func TestAliasMentioned_NoAliasNeverMatches(t *testing.T) {
	if AliasMentioned("bot", nil) || AliasMentioned("bot", []string{"", "  "}) {
		t.Error("no alias matched")
	}
	if MentionsSelf(store.Message{Body: "bot"}, selfIDs, nil) {
		t.Error("an empty alias list never makes a mention")
	}
	if !MentionsSelf(store.Message{Body: "@bot hi"}, selfIDs, []string{"bot"}) {
		t.Error("an alias in the body is a mention")
	}
}

func TestNormalizeAliases(t *testing.T) {
	got, err := NormalizeAliases([]string{" @Bot ", "bot", "Agent   Smith"})
	if err != nil || !reflect.DeepEqual(got, []string{"Bot", "Agent Smith"}) {
		t.Errorf("got %q, %v", got, err)
	}
	if got, err := NormalizeAliases(nil); err != nil || len(got) != 0 {
		t.Errorf("empty: %q, %v", got, err)
	}
	var eleven []string
	for n := range 11 {
		eleven = append(eleven, fmt.Sprintf("alias%d", n))
	}
	for _, values := range [][]string{{""}, {"@"}, {"   "}, {strings.Repeat("x", 65)}, {"a\x00b"}, {"a\u200bb"}, {"!!!"}, eleven} {
		if got, err := NormalizeAliases(values); err == nil {
			t.Errorf("%q accepted: %q", values, got)
		}
	}
	if _, err := NormalizeAliases([]string{"ok", ""}); err == nil || !strings.Contains(err.Error(), "alias 2") {
		t.Errorf("the error names the index: %v", err)
	}
}

func TestEffectiveTrigger(t *testing.T) {
	mention, all := "mention", "all"
	for _, c := range []struct {
		kind  string
		count int
		room  *string
		def   string
		want  string
	}{
		{"dm", 2, nil, "mention", "all"},
		{"matrix", 2, nil, "mention", "all"},
		{"matrix", 3, nil, "mention", "mention"},
		{"group", 2, nil, "mention", "mention"},
		{"dm", 2, &mention, "all", "mention"},
		{"group", 9, &all, "mention", "all"},
		{"", 0, nil, "mention", "mention"},
		{"group", 9, nil, "nonsense", "mention"},
		{"group", 9, nil, "", "mention"},
	} {
		if got := EffectiveTrigger(c.kind, c.count, c.room, c.def); got != c.want {
			t.Errorf("%+v: %s", c, got)
		}
	}
}

func TestStripMention(t *testing.T) {
	ids, aliases := []string{"@assistant:example.com"}, []string{"Assistant", "agent smith"}
	for body, want := range map[string]string{
		"@assistant 2":              "2",
		"assistant: 2":              "2",
		"Assistant, 2":              "2",
		"@ASSISTANT   2":            "2",
		"2":                         "2",
		"see @assistant2":           "see @assistant2",
		"@assistant2 2":             "@assistant2 2",
		"@assistant:example.com 2":  "2",
		"@assistant:evil.example 2": "@assistant:evil.example 2",
		"agent smith: yes":          "yes",
		"2 assistant":               "2 assistant",
		"@assistant":                "",
		"":                          "",
		"  @assistant 1, 2":         "1, 2",
		"\u00c5gent smith 2":        "\u00c5gent smith 2",
		"@assistant\n\nsecond line": "second line",
		"xassistant 2":              "xassistant 2",
		"@me 2":                     "@me 2",
	} {
		if got := StripMention(body, ids, aliases); got != want {
			t.Errorf("%q: got %q, want %q", body, got, want)
		}
	}
	if got := StripMention("@assistant 2", nil, nil); got != "@assistant 2" {
		t.Errorf("no names: %q", got)
	}
}
