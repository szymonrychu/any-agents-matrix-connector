// Package chunks splits an agent's text into Matrix message bodies.
package chunks

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

var blankLine = regexp.MustCompile(`\n[ \t]*\n`)

// Split cuts text into chunks of at most limit characters (limit below 1 counts as 1). It cuts at
// the last blank line that starts within the limit, else at the last line break, else at the limit,
// and strips every chunk of leading and trailing blank lines. Blank text gives no chunk.
func Split(text string, limit int) []string {
	limit = max(limit, 1)
	var out []string
	rest := stripBlankLines(text)
	for rest != "" {
		if utf8.RuneCountInString(rest) <= limit {
			out = append(out, rest)
			break
		}
		cut := cutAt(rest, limit)
		if chunk := stripBlankLines(rest[:cut]); chunk != "" {
			out = append(out, chunk)
		}
		rest = stripBlankLines(rest[cut:])
	}
	return out
}

func stripBlankLines(text string) string {
	lines := strings.Split(text, "\n")
	start, end := 0, len(lines)
	for start < end && strings.TrimSpace(lines[start]) == "" {
		start++
	}
	for end > start && strings.TrimSpace(lines[end-1]) == "" {
		end--
	}
	return strings.Join(lines[start:end], "\n")
}

// cutAt is the byte offset where the chunk that starts text ends; text is longer than limit characters.
func cutAt(text string, limit int) int {
	window := runeOffset(text, limit+1) // bytes of the first limit+1 characters
	paragraph := 0
	for _, m := range blankLine.FindAllStringIndex(text, -1) {
		if utf8.RuneCountInString(text[:m[0]]) > limit {
			break
		}
		paragraph = m[0]
	}
	if paragraph > 0 {
		return paragraph
	}
	if i := strings.LastIndexByte(text[:window], '\n'); i > 0 {
		return i
	}
	return runeOffset(text, limit)
}

// runeOffset is the byte offset of the n-th character of s.
func runeOffset(s string, n int) int {
	for i := range s {
		if n == 0 {
			return i
		}
		n--
	}
	return len(s)
}
