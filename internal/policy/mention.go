// Package policy decides which messages are meant for the bot.
package policy

import (
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
)

// matrixTo is the start of a link to a person.
const matrixTo = "https://matrix.to/#/"

// MentionsSelf tells whether the message is meant for the bot: its m.mentions names one of
// selfIDs or its formatted body links to one of them.
func MentionsSelf(m contract.Message, selfIDs []string) bool {
	for _, id := range m.MentionIDs {
		if id != "" && slices.Contains(selfIDs, id) {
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
	return false
}

// ForAgent tells whether a message of a room with trigger Mention is meant for the bot. names are
// its account names in the room, searched for when the room lists no words; toOwn says that the
// message replies to one of the bot's.
func ForAgent(m contract.Message, selfIDs, words, names []string, toOwn bool) bool {
	if toOwn {
		return true
	}
	if m.Media != nil && m.Body == "" {
		return false
	}
	search := words
	if len(search) == 0 {
		search = names
	}
	if AliasMentioned(m.Body, search) {
		return true
	}
	// In a reply m.mentions can be copied from the quoted message: only a link counts.
	if m.ReplyTo != "" {
		m.MentionIDs = nil
	}
	// A real mention counts beside a list only when the list means the account it names.
	return MentionsSelf(m, selfIDs) &&
		(len(words) == 0 || slices.ContainsFunc(names, func(name string) bool { return AliasMentioned(name, words) }))
}

// NormalizeWords cleans the mention words of a room: trimmed, one leading "@" dropped unless
// nothing would be left, white space collapsed, no duplicates without case.
func NormalizeWords(values []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, v := range values {
		v = strings.TrimFunc(v, unicode.IsSpace)
		if rest, ok := strings.CutPrefix(v, "@"); ok && strings.TrimFunc(rest, unicode.IsSpace) != "" {
			v = rest
		}
		v = strings.Join(strings.Fields(v), " ")
		if key := collapse(v); key != "" && !seen[key] {
			seen[key] = true
			out = append(out, v)
		}
	}
	return out
}

// AliasMentioned tells whether body holds one of the words as a whole word. Case is folded, runs
// of white space match one another, and a "@" in front is no word character.
func AliasMentioned(body string, words []string) bool {
	text := collapse(body)
	for _, w := range words {
		if word := collapse(w); word != "" && containsWord(text, word) {
			return true
		}
	}
	return false
}

func isWord(r rune) bool { return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r) }

// collapse folds the case of s and makes every run of white space one space.
func collapse(s string) string { return strings.Join(strings.Fields(cases.Fold().String(s)), " ") }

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
		_, size := utf8.DecodeRuneInString(text[start:])
		from = start + size
	}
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

var commandName = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9:_-]*$`)

// IsSpace is white space as Claude Code's parser (JavaScript) has it.
func IsSpace(r rune) bool { return r == '\ufeff' || r != '\u0085' && unicode.IsSpace(r) }

// Invisible tells whether r shows nothing: the paste into Claude Code drops it before the prompt
// is parsed. Some of these are white space too.
func Invisible(r rune) bool {
	return unicode.In(r, unicode.Cc, unicode.Cf, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector)
}

// Visible is the index of the first character that a reader sees, -1 without one: white space
// and invisible characters are passed over.
func Visible(s string) int {
	return strings.IndexFunc(s, func(r rune) bool {
		return !unicode.IsSpace(r) && !Invisible(r)
	})
}

// IsCommand tells whether Claude Code would run text as a slash command: a "/" first, then a
// command name. Invisible characters count for nothing.
func IsCommand(text string) bool {
	at := Visible(text)
	if at < 0 || text[at] != '/' {
		return false
	}
	name := text[at+1:]
	// Claude Code turns U+0085 into a new line, which ends the name.
	if end := strings.IndexFunc(name, func(r rune) bool { return IsSpace(r) || r == '\u0085' }); end >= 0 {
		name = name[:end]
	}
	return commandName.MatchString(strings.Map(func(r rune) rune {
		if Invisible(r) {
			return -1
		}
		return r
	}, name))
}

// Command gives a message without one leading mention word, and whether it is a command that the
// room lets run: a slash command, or a "!" with something visible behind it.
func Command(body string, mentionWords []string, allowed contract.Allowed) (string, bool) {
	text := stripMention(body, mentionWords)
	at := Visible(text)
	excl := at >= 0 && text[at] == '!' && Visible(text[at+1:]) >= 0
	return text, allowed.Slash && IsCommand(text) || allowed.Excl && excl
}

// stripMention removes a mention word from the start of body, with or without "@", as a whole
// word, followed by white space, a comma or a colon. Other text is returned as it came.
func stripMention(body string, words []string) string {
	text := strings.TrimPrefix(strings.TrimLeftFunc(body, unicode.IsSpace), "@")
	best := -1
	for _, word := range words {
		best = max(best, mentionLen(text, strings.TrimPrefix(word, "@")))
	}
	if best < 0 {
		return body
	}
	return strings.TrimFunc(text[best:], func(r rune) bool { return unicode.IsSpace(r) || r == ',' || r == ':' })
}

// mentionLen returns how many bytes of text the word takes at its start, -1 if it is not there
// as a whole word.
func mentionLen(text, word string) int {
	want := collapse(word)
	if want == "" {
		return -1
	}
	runes := []rune(text)
	for k := 1; k <= len(runes) && k <= 4*utf8.RuneCountInString(word)+4; k++ {
		head := string(runes[:k])
		if collapse(head) != want {
			continue
		}
		next, _ := utf8.DecodeRuneInString(text[len(head):])
		if len(head) == len(text) || next == ',' || next == ':' || unicode.IsSpace(next) {
			return len(head)
		}
	}
	return -1
}
