// Package safetext makes text chosen by strangers fit for a person's eyes: control characters go,
// and characters that change how text runs or cannot be seen are shown as their code, [U202E].
package safetext

import (
	"strings"
	"unicode"
)

// Limit is Clean cut after n characters, never inside a [Uxxxx] code.
func Limit(s string, n int) string {
	var b strings.Builder
	count := 0
	for _, r := range s {
		piece := Clean(string(r))
		count += len([]rune(piece))
		if count > n {
			break
		}
		b.WriteString(piece)
	}
	return b.String()
}

// Clean removes control characters, shows hidden ones by their code and turns line breaks and
// tabs into spaces.
func Clean(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\n' || r == '\r' || r == '\t' || r == '\u2028' || r == '\u2029' || r == '\u0085':
			b.WriteByte(' ')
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
