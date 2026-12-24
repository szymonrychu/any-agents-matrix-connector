package admin

import "github.com/szymonrychu/any-agents-matrix-connector/internal/safetext"

// safe makes a name, a title or any other short text from somebody else fit for the owner's eyes:
// line breaks become spaces, control characters go, and characters that change how text runs or
// that cannot be seen (right-to-left marks, zero-width characters and the like) are shown as
// their code, like [U202E], so that two people who look the same can be told apart. The same
// idea as the rule for names in the prompt (R27), but that one removes them and has to stay as it is.
func safe(s string) string { return safetext.Line(s) }

// safeText is safe for a message: line breaks and tabs stay.
func safeText(s string) string { return safetext.Clean(s, true) }

// kindWord names a kind of chat in plain words.
func kindWord(kind string) string {
	switch kind {
	case "dm":
		return "private chat"
	case "group":
		return "group chat"
	case "matrix":
		return "Matrix chat"
	case "infrastructure":
		return "system chat"
	case "":
		return ""
	}
	return "chat"
}

// ruleKindWord names the kind of an access rule in plain words.
func ruleKindWord(kind string) string {
	switch kind {
	case "user":
		return "person"
	case "facebook":
		return "Facebook id"
	case "room":
		return "chat"
	case "alias":
		return "chat address"
	case "display_name":
		return "display name"
	}
	return "other"
}
