package policy

import (
	"fmt"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

// Limits of the aliases of a room.
const (
	MaxAliases    = 10
	MaxAliasChars = 64
)

// NormalizeAliases cleans the aliases of a room: strips them, drops one leading "@", collapses
// white space, refuses empty, overlong, control or format characters and aliases without a
// letter or digit, and drops duplicates (the first spelling wins). The error names the 1-based
// index.
func NormalizeAliases(values []string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	for i, raw := range values {
		n := i + 1
		v := strings.TrimFunc(raw, isSpace)
		if rest, ok := strings.CutPrefix(v, "@"); ok {
			v = strings.TrimFunc(rest, isSpace)
		}
		v = strings.Join(strings.FieldsFunc(v, isSpace), " ")
		switch {
		case v == "":
			return nil, fmt.Errorf("alias %d is empty", n)
		case utf8.RuneCountInString(v) > MaxAliasChars:
			return nil, fmt.Errorf("alias %d is longer than %d characters", n, MaxAliasChars)
		case strings.ContainsFunc(v, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }):
			return nil, fmt.Errorf("alias %d contains a control or format character", n)
		case !strings.ContainsFunc(v, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsNumber(r) }):
			return nil, fmt.Errorf("alias %d has no letter or digit", n)
		}
		if key := fold(v); !seen[key] {
			seen[key] = true
			out = append(out, v)
		}
	}
	if len(out) > MaxAliases {
		return nil, fmt.Errorf("more than %d aliases", MaxAliases)
	}
	return out, nil
}

func isWord(r rune) bool { return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r) }

// collapse folds the case of s and makes every run of white space one space.
func collapse(s string) string {
	return strings.Join(strings.FieldsFunc(cases.Fold().String(s), isSpace), " ")
}

// containsWord tells whether word occurs in text with no word character on either side.
func containsWord(text, word string) bool {
	for from := 0; ; {
		at := strings.Index(text[from:], word)
		if at < 0 {
			return false
		}
		start, end := from+at, from+at+len(word)
		before, _ := utf8.DecodeLastRuneInString(text[:start])
		after, _ := utf8.DecodeRuneInString(text[end:])
		if (start == 0 || !isWord(before)) && (end == len(text) || !isWord(after)) {
			return true
		}
		from = start + 1
		for from < len(text) && !utf8.RuneStart(text[from]) {
			from++
		}
	}
}

// AliasMentioned tells whether body holds one of the aliases as a whole word. Case is folded,
// runs of white space match one another, and a "@" in front is no word character. A display
// name never counts unless it is an alias.
func AliasMentioned(body string, aliases []string) bool {
	text := collapse(body)
	for _, alias := range aliases {
		if word := collapse(alias); word != "" && containsWord(text, word) {
			return true
		}
	}
	return false
}

// matrixTo is the start of a link to a person.
const matrixTo = "https://matrix.to/#/"

// MentionsSelf tells whether the message is meant for the bot: its m.mentions names one of
// selfIDs, its formatted body links to one of them, or the body holds an alias.
func MentionsSelf(m store.Message, selfIDs, aliases []string) bool {
	for _, id := range m.MentionIDs {
		if id != "" && containsString(selfIDs, id) {
			return true
		}
	}
	if m.FormattedBody != "" {
		for _, id := range selfIDs {
			if id != "" && (linksTo(m.FormattedBody, id) || linksTo(m.FormattedBody, url.QueryEscape(id))) {
				return true
			}
		}
	}
	return AliasMentioned(m.Body, aliases)
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// linksTo tells whether html links to id, not to a longer id that starts the same way.
func linksTo(html, id string) bool {
	target := matrixTo + id
	for from := 0; ; {
		at := strings.Index(html[from:], target)
		if at < 0 {
			return false
		}
		end := from + at + len(target)
		if end == len(html) || strings.ContainsRune("\"'?#<>& \t\r\n/", rune(html[end])) {
			return true
		}
		from += at + 1
	}
}

// EffectiveTrigger is "all" or "mention": the room's own trigger if it has one, else all for a
// DM or a bridged chat of two, else groupDefault. Anything but "all" means mention.
func EffectiveTrigger(kind string, memberCount int, roomTrigger *string, groupDefault string) string {
	trigger := groupDefault
	switch {
	case roomTrigger != nil && *roomTrigger != "":
		trigger = *roomTrigger
	case kind == "dm" || (kind == "matrix" && memberCount <= 2):
		trigger = "all"
	}
	if trigger == "all" {
		return "all"
	}
	return "mention"
}

// StripMention removes a mention of the bot from the start of body, so "@assistant 2" and
// "assistant: 2" are answers like "2". The mention is a self id, the local part of one, or an
// alias, with or without "@", as a whole word, followed by white space, a comma or a colon.
// A colon that leads into a server name ("@assistant:example.com") does not end a mention unless
// the whole id is one. Other text is returned as it came.
func StripMention(body string, selfIDs, aliases []string) string {
	var names []string
	for _, id := range selfIDs {
		names = append(names, id, strings.TrimPrefix(strings.SplitN(id, ":", 2)[0], "@"))
	}
	names = append(names, aliases...)
	text := strings.TrimLeftFunc(body, isSpace)
	text = strings.TrimPrefix(text, "@")
	best := -1
	for _, name := range names {
		if name = strings.TrimPrefix(strings.TrimSpace(name), "@"); name == "" {
			continue
		}
		if n := mentionLen(text, name); n > best {
			best = n
		}
	}
	if best < 0 {
		return body
	}
	return strings.TrimFunc(text[best:], func(r rune) bool { return isSpace(r) || r == ',' || r == ':' })
}

// mentionLen returns how many bytes of text the name takes at its start, -1 if it is not there
// as a whole word.
func mentionLen(text, name string) int {
	want := collapse(name)
	if want == "" {
		return -1
	}
	runes := []rune(text)
	for k := 1; k <= len(runes) && k <= 4*utf8.RuneCountInString(name)+4; k++ {
		if collapse(string(runes[:k])) != want {
			continue
		}
		rest := string(runes[k:])
		next, size := utf8.DecodeRuneInString(rest)
		switch {
		case rest == "":
			return len(string(runes[:k]))
		case isWord(next):
			continue
		case next == ':' && !isEnd(rest[size:]):
			continue
		case next == ',' || next == ':' || isSpace(next):
			return len(string(runes[:k]))
		}
	}
	return -1
}

func isEnd(s string) bool {
	r, _ := utf8.DecodeRuneInString(s)
	return s == "" || isSpace(r)
}
