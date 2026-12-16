// Package policy decides who may talk to an agent and where an agent may write. Rules, subjects
// and decisions are plain values; only Intake reads the database. Every unclear case is a no:
// an unknown list, kind or default policy never grants access.
package policy

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
)

// The reasons of a refusal by the room itself or by the default.
const (
	RoomInfrastructure = "room_infrastructure"
	RoomEncrypted      = "room_encrypted"
	NotAllowed         = "not_allowed"
)

// Where a Decision came from.
const (
	SourceRoom    = "room"
	SourceRule    = "rule"
	SourceDefault = "default"
)

// Limits of a rule value.
const (
	MaxValueChars       = 255
	MaxDisplayNameChars = 128
)

const (
	listAllow = "allow"
	listDeny  = "deny"
)

var (
	denyKinds   = []string{"user", "facebook", "room", "alias", "display_name"}
	allowKinds  = []string{"user", "facebook", "room", "alias"}
	roomKinds   = []string{"room", "alias"}
	senderKinds = []string{"user", "facebook"}
	// memberDenyKinds are the deny rules that a member of a room brings along.
	memberDenyKinds = []string{"user", "facebook", "display_name"}
)

// Denied is the reason of a refusal by a deny rule of that kind.
func Denied(kind string) string { return "denied: " + kind }

// Rule is one access rule. ID orders the rules: the lowest id that matches answers.
type Rule struct {
	ID                int64
	List, Kind, Value string
}

// Subject is what a decision is about: a room, and the sender of a message unless SenderID is
// empty (a decision about the room alone). SenderFacebookID is the result of
// config.Identity.FacebookID; nothing here derives it again.
type Subject struct {
	RoomID, RoomAlias, RoomKind string
	Encrypted                   bool
	SenderID, SenderFacebookID  string
	SenderName                  string
}

// Decision is the outcome. RuleID is 0 when no rule decided.
type Decision struct {
	Allowed bool
	Reason  string
	RuleID  int64
	Source  string
}

func isSpace(r rune) bool { return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f) }

func hasSpaceOrControl(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return isSpace(r) || unicode.IsControl(r) })
}

// ValidateRule returns the rule with its value cleaned, or an error that starts with the field.
func ValidateRule(list, kind, value string) (Rule, error) {
	var kinds []string
	switch list {
	case listAllow:
		kinds = allowKinds
	case listDeny:
		kinds = denyKinds
	default:
		return Rule{}, fmt.Errorf("list: must be one of allow, deny")
	}
	if list == listAllow && kind == "display_name" {
		return Rule{}, fmt.Errorf("kind: display_name cannot be an allow rule; display names are chosen by the sender and cannot grant access")
	}
	if !slices.Contains(kinds, kind) {
		return Rule{}, fmt.Errorf("kind: must be one of %s for %s", strings.Join(kinds, ", "), list)
	}
	value = strings.TrimFunc(value, isSpace)
	if n := utf8.RuneCountInString(value); n < 1 || n > MaxValueChars {
		return Rule{}, fmt.Errorf("value: must be 1 to %d characters", MaxValueChars)
	}
	if kind == "display_name" {
		if utf8.RuneCountInString(value) > MaxDisplayNameChars {
			return Rule{}, fmt.Errorf("value: must be 1 to %d characters", MaxDisplayNameChars)
		}
	} else if !validFormat(kind, value) {
		return Rule{}, fmt.Errorf("value: %s must be %s", kind, formatHint[kind])
	}
	return Rule{List: list, Kind: kind, Value: value}, nil
}

var formatHint = map[string]string{
	"user":     "a Matrix user id like @local:server",
	"facebook": "1 to 32 digits",
	"room":     "a Matrix room id like !id:server or, for room version 12, !id",
	"alias":    "a Matrix room alias like #alias:server",
}

func validFormat(kind, value string) bool {
	switch kind {
	case "user":
		return matrixID(value, '@', false)
	case "room":
		return matrixID(value, '!', true)
	case "alias":
		return matrixID(value, '#', false)
	case "facebook":
		return len(value) <= 32 && !strings.ContainsFunc(value, func(r rune) bool { return r < '0' || r > '9' })
	}
	return false
}

// matrixID checks sigil, a local part without a colon and, unless serverOptional, a server part.
func matrixID(value string, sigil byte, serverOptional bool) bool {
	if value == "" || value[0] != sigil || hasSpaceOrControl(value) {
		return false
	}
	local, server, hasServer := strings.Cut(value[1:], ":")
	if local == "" {
		return false
	}
	if hasServer {
		return server != ""
	}
	return serverOptional
}

func fold(s string) string { return cases.Fold().String(s) }

func (s Subject) matches(r Rule) bool {
	switch r.Kind {
	case "room":
		return r.Value != "" && r.Value == s.RoomID
	case "alias":
		return r.Value != "" && r.Value == s.RoomAlias
	}
	if s.SenderID == "" {
		return false
	}
	switch r.Kind {
	case "user":
		return r.Value == s.SenderID
	case "facebook":
		return r.Value != "" && r.Value == s.SenderFacebookID
	case "display_name":
		return s.SenderName != "" && fold(r.Value) == fold(s.SenderName)
	}
	return false
}

// lowerID says whether the rule number a is named before b: a rule without a number yet (0) is
// named after every numbered one.
func lowerID(a, b int64) bool {
	if (a == 0) != (b == 0) {
		return b == 0
	}
	return a < b
}

// first returns the matching rule of the list with the lowest number, restricted to kinds.
func first(rules []Rule, list string, kinds []string, s Subject) (Rule, bool) {
	var found Rule
	ok := false
	for _, r := range rules {
		if r.List != list || !slices.Contains(kinds, r.Kind) || !s.matches(r) {
			continue
		}
		if !ok || lowerID(r.ID, found.ID) {
			found, ok = r, true
		}
	}
	return found, ok
}

func roomRefusal(s Subject) (Decision, bool) {
	switch {
	case s.RoomKind == "infrastructure":
		return Decision{false, RoomInfrastructure, 0, SourceRoom}, true
	case s.Encrypted:
		return Decision{false, RoomEncrypted, 0, SourceRoom}, true
	}
	return Decision{}, false
}

func byDefault(def string) Decision {
	if def == "allow" {
		return Decision{true, "", 0, SourceDefault}
	}
	return Decision{false, NotAllowed, 0, SourceDefault}
}

func denied(r Rule) Decision  { return Decision{false, Denied(r.Kind), r.ID, SourceRule} }
func allowed(r Rule) Decision { return Decision{true, "", r.ID, SourceRule} }

// Evaluate decides a message, or a room when s has no sender. Infrastructure and encrypted rooms
// are refused first, then the lowest deny rule, then a room or alias allow rule, then a user or
// Facebook allow rule, then def. Any def other than "allow" means deny.
func Evaluate(s Subject, rules []Rule, def string) Decision {
	if d, refused := roomRefusal(s); refused {
		return d
	}
	if r, ok := first(rules, listDeny, denyKinds, s); ok {
		return denied(r)
	}
	if r, ok := first(rules, listAllow, roomKinds, s); ok {
		return allowed(r)
	}
	if r, ok := first(rules, listAllow, senderKinds, s); ok {
		return allowed(r)
	}
	return byDefault(def)
}

// EvaluateAgentRoom decides whether agents may post to a room. An agent send has no sender, so
// the room alone would be refused when only a user or Facebook rule allows it, and a deny rule
// on a member would be missed. In order: an infrastructure or encrypted room is refused; a
// room or alias deny rule refuses; a deny rule matching a member refuses (the lowest rule id
// answers); a room or alias allow rule allows; a member that Evaluate allows allows the room;
// else not_allowed. members are the current people in the room, not the bot and not the bridge.
func EvaluateAgentRoom(room Subject, members []Subject, rules []Rule, def string) Decision {
	if d, refused := roomRefusal(room); refused {
		return d
	}
	deny, found := first(rules, listDeny, roomKinds, room)
	if !found {
		for _, m := range members {
			if r, ok := first(rules, listDeny, memberDenyKinds, m); ok && (!found || lowerID(r.ID, deny.ID)) {
				deny, found = r, true
			}
		}
	}
	if found {
		return denied(deny)
	}
	if r, ok := first(rules, listAllow, roomKinds, room); ok {
		return allowed(r)
	}
	var best *Decision
	for _, m := range members {
		d := Evaluate(m, rules, def)
		if !d.Allowed {
			continue
		}
		if best == nil || cmp.Or(cmp.Compare(boolInt(d.RuleID == 0), boolInt(best.RuleID == 0)), cmp.Compare(d.RuleID, best.RuleID)) < 0 {
			best = &d
		}
	}
	if best != nil {
		return *best
	}
	return Decision{false, NotAllowed, 0, SourceDefault}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// IsAdmin tells whether the person is listed by Matrix user id or by Facebook id.
func IsAdmin(userID, facebookID string, admins []string) bool {
	return (userID != "" && slices.Contains(admins, userID)) || (facebookID != "" && slices.Contains(admins, facebookID))
}
