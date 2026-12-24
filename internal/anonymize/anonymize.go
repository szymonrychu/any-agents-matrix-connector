// Package anonymize gives people the pseudonyms that an agent sees in a room with hidden names,
// and finds a pseudonym in a text so that it never reaches the chat.
//
// A person is user-<sha> (admin-<sha> when listed as an admin), <sha> being the first 12 hex
// characters of a plain sha256 of the Matrix user id. Message bodies are never rewritten. Text
// is compared in a folded form (NFKC, case folded, NFKC again, invisible characters dropped)
// and only whole words match; every match maps back to its span in the original text.
package anonymize

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"sort"
	"strings"
	"unicode"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/policy"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

// Refusal is the reason of a send whose text holds a pseudonym.
const Refusal = "pseudonym_disclosed"

const digestChars = 12

// Pseudonym is user-<sha> or, for an admin, admin-<sha>.
func Pseudonym(userID string, admin bool) string {
	sum := sha256.Sum256([]byte(userID))
	prefix := "user-"
	if admin {
		prefix = "admin-"
	}
	return prefix + hex.EncodeToString(sum[:])[:digestChars]
}

// ignorable are the code points that show nothing; they are dropped before comparing.
var ignorable = []unicode.Range16{
	{Lo: 0x034F, Hi: 0x034F, Stride: 1},
	{Lo: 0x115F, Hi: 0x1160, Stride: 1},
	{Lo: 0x17B4, Hi: 0x17B5, Stride: 1},
	{Lo: 0x180B, Hi: 0x180F, Stride: 1},
	{Lo: 0x3164, Hi: 0x3164, Stride: 1},
	{Lo: 0xFE00, Hi: 0xFE0F, Stride: 1},
	{Lo: 0xFFA0, Hi: 0xFFA0, Stride: 1},
}

var ignorableTable = &unicode.RangeTable{R16: ignorable}

func isIgnorable(r rune) bool {
	if unicode.Is(unicode.Cf, r) || (r >= 0xE0000 && r <= 0xE0FFF) {
		return true
	}
	return r <= 0xFFFF && unicode.Is(ignorableTable, r)
}

// folded is a text in its comparison form; start and end give the span of the source runes
// behind each folded rune.
type folded struct {
	runes      []rune
	start, end []int
}

func isCombining(r rune) bool { return norm.NFC.PropertiesString(string(r)).CCC() != 0 }

// fold folds each base character together with the combining marks after it, so a decomposed
// accent composes like the precomposed one.
func fold(text []rune) folded {
	var f folded
	for i := 0; i < len(text); {
		j := i + 1
		for j < len(text) && isCombining(text[j]) {
			j++
		}
		nfkc := norm.NFKC.String(string(text[i:j]))
		for _, r := range norm.NFKC.String(cases.Fold().String(nfkc)) {
			if !isIgnorable(r) {
				f.runes = append(f.runes, r)
				f.start = append(f.start, i)
				f.end = append(f.end, j)
			}
		}
		i = j
	}
	return f
}

func isWord(r rune) bool { return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r) }

func isHex(r rune) bool { return (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') }

func hasPrefix(runes []rune, at int, prefix string) bool {
	p := []rune(prefix)
	return at+len(p) <= len(runes) && slices.Equal(runes[at:at+len(p)], p)
}

// Disclosed returns the pseudonym tokens in text as first written there, each once (compared
// folded), in order of appearance.
func Disclosed(text string) []string {
	src := []rune(text)
	f := fold(src)
	var found []string
	seen := map[string]bool{}
	for i := 0; i < len(f.runes); i++ {
		if i > 0 && ((f.runes[i-1] >= 'a' && f.runes[i-1] <= 'z') || (f.runes[i-1] >= '0' && f.runes[i-1] <= '9')) {
			continue
		}
		prefix := ""
		switch {
		case hasPrefix(f.runes, i, "user-"):
			prefix = "user-"
		case hasPrefix(f.runes, i, "admin-"):
			prefix = "admin-"
		default:
			continue
		}
		digest := i + len(prefix)
		end := digest + digestChars
		if end > len(f.runes) || slices.ContainsFunc(f.runes[digest:end], func(r rune) bool { return !isHex(r) }) {
			continue
		}
		if end < len(f.runes) && f.runes[end] >= 'g' && f.runes[end] <= 'z' {
			continue
		}
		token := string(f.runes[i:end])
		if !seen[token] {
			seen[token] = true
			found = append(found, string(src[f.start[i]:f.end[end-1]]))
		}
		i = end - 1
	}
	return found
}

// DisclosureMessage says why a text with pseudonyms is not sent, for the agent that wrote it.
func DisclosureMessage(tokens []string) string {
	return "contains the pseudonym(s) " + strings.Join(tokens, ", ") + "; pseudonyms (user-<sha>, admin-<sha>) " +
		"must not be sent to the chat, refer to the person differently (for example by the " +
		"name the chat users gave, or without naming them)"
}

type span struct {
	start, end int
	label      string
}

// find returns where the words of name occur in f as whole words, with the label.
func find(f folded, name, label string) []span {
	words := strings.Fields(string(fold([]rune(name)).runes))
	if len(words) == 0 {
		return nil
	}
	var out []span
	for i := 0; i < len(f.runes); i++ {
		if i > 0 && isWord(f.runes[i-1]) {
			continue
		}
		at := i
		for n, word := range words {
			if n > 0 {
				gap := at
				for at < len(f.runes) && unicode.IsSpace(f.runes[at]) {
					at++
				}
				if at == gap {
					at = -1
					break
				}
			}
			if !hasPrefix(f.runes, at, word) {
				at = -1
				break
			}
			at += len([]rune(word))
		}
		if at >= 0 && (at == len(f.runes) || !isWord(f.runes[at])) && at > i {
			out = append(out, span{f.start[i], f.end[at-1], label})
		}
	}
	return out
}

// Replace puts the label for every whole occurrence of a name in text, the longest match first.
func Replace(text string, labels map[string]string) string {
	src := []rune(text)
	f := fold(src)
	names := make([]string, 0, len(labels))
	for name := range labels {
		names = append(names, name)
	}
	sort.Strings(names)
	var spans []span
	for _, name := range names {
		spans = append(spans, find(f, name, labels[name])...)
	}
	sort.SliceStable(spans, func(a, b int) bool {
		if spans[a].start != spans[b].start {
			return spans[a].start < spans[b].start
		}
		return spans[a].end-spans[a].start > spans[b].end-spans[b].start
	})
	var out strings.Builder
	at := 0
	for _, s := range spans {
		if s.start < at {
			continue
		}
		out.WriteString(string(src[at:s.start]))
		out.WriteString(s.label)
		at = s.end
	}
	out.WriteString(string(src[at:]))
	return out.String()
}

// Labeler gives the pseudonyms of one deployment.
type Labeler struct {
	admins     []string
	facebookID func(string) string
}

// NewLabeler returns a Labeler. admins lists Matrix user ids or Facebook ids; facebookID is
// config.Identity.FacebookID and may be nil.
func NewLabeler(admins []string, facebookID func(string) string) *Labeler {
	if facebookID == nil {
		facebookID = func(string) string { return "" }
	}
	return &Labeler{admins: slices.Clone(admins), facebookID: facebookID}
}

// User is the pseudonym of a person.
func (l *Labeler) User(id string) string {
	return Pseudonym(id, policy.IsAdmin(id, l.facebookID(id), l.admins))
}

// Sender is the pseudonym of the sender of a message.
func (l *Labeler) Sender(r store.Inbound) string { return l.User(r.Sender) }

// Room is the name of a room as the agent sees it, empty when there is none. A DM is named
// after the pseudonyms of its people, as its own name is the other person's name; any other room
// keeps its name with the names of its members replaced. Excluded ids (the bot and the bridge)
// are not people.
func (l *Labeler) Room(name, kind string, members []store.RoomMember, excluded []string) string {
	var people []store.RoomMember
	for _, m := range members {
		if !slices.Contains(excluded, m.UserID) {
			people = append(people, m)
		}
	}
	if kind == "dm" {
		labels := make([]string, len(people))
		for n, m := range people {
			labels[n] = l.User(m.UserID)
		}
		return strings.Join(labels, ", ")
	}
	if name == "" {
		return ""
	}
	names := map[string]string{}
	for _, m := range people {
		if m.DisplayName != nil && *m.DisplayName != "" {
			names[*m.DisplayName] = l.User(m.UserID)
		}
	}
	return Replace(name, names)
}
