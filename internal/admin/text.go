package admin

import (
	"strings"
	"unicode"
)

// safe makes a name, a title or any other short text from somebody else fit for the owner's eyes:
// line breaks become spaces, control characters go, and characters that change how text runs or
// that cannot be seen (right-to-left marks, zero-width characters and the like) are shown as
// their code, like [U202E], so that two people who look the same can be told apart. The same
// idea as the rule for names in the prompt (R27), but that one removes them and has to stay as it is.
func safe(s string) string { return clean(s, false) }

// safeText is safe for a message: line breaks and tabs stay.
func safeText(s string) string { return clean(s, true) }

func clean(s string, keepBreaks bool) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\n' || r == '\r' || r == '\t' || r == '\u2028' || r == '\u2029' || r == '\u0085':
			if keepBreaks && r != '\u2028' && r != '\u2029' && r != '\u0085' {
				b.WriteRune(r)
			} else {
				b.WriteByte(' ')
			}
		case unicode.IsControl(r):
			// dropped
		case unicode.Is(unicode.Cf, r) || r == '\u00ad' || r == '\u034f' || r == '\u115f' || r == '\u1160' || r == '\u3164' || r == '\uffa0' || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r):
			b.WriteString("[U")
			b.WriteString(strings.ToUpper(hex4(r)))
			b.WriteByte(']')
		case !unicode.IsPrint(r) && r != ' ':
			b.WriteString("[U")
			b.WriteString(strings.ToUpper(hex4(r)))
			b.WriteByte(']')
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func hex4(r rune) string {
	const digits = "0123456789abcdef"
	var out []byte
	for v := int(r); v > 0; v >>= 4 {
		out = append([]byte{digits[v&15]}, out...)
	}
	for len(out) < 4 {
		out = append([]byte{'0'}, out...)
	}
	return string(out)
}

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
