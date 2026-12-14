// Package chunks splits an agent's text into Matrix message bodies.
package chunks

import "strings"

// Split cuts text into chunks of at most limit characters (limit below 1 counts as 1). It cuts at
// the last blank line that starts within the limit, else at the last line break, else at the limit,
// and strips every chunk of leading and trailing blank lines. Blank text gives no chunk.
func Split(text string, limit int) []string {
	limit = max(limit, 1)
	var out []string
	rest := stripBlankLines(text)
	for rest != "" {
		if runeOffset(rest, limit) == len(rest) { // at most limit characters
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

// isBlank tells that a line has nothing but white space.
func isBlank(line string) bool { return strings.TrimSpace(line) == "" }

// stripBlankLines removes blank lines from the start and the end. It looks only at those lines.
func stripBlankLines(s string) string {
	for {
		nl := strings.IndexByte(s, '\n')
		if nl < 0 {
			if isBlank(s) {
				return ""
			}
			break
		}
		if !isBlank(s[:nl]) {
			break
		}
		s = s[nl+1:]
	}
	for {
		nl := strings.LastIndexByte(s, '\n')
		if nl < 0 || !isBlank(s[nl+1:]) {
			return s
		}
		s = s[:nl]
	}
}

// cutAt is the byte offset where the chunk that starts text ends; text is longer than limit characters.
// It looks only at the first limit+1 characters (a blank line has to start inside them).
func cutAt(text string, limit int) int {
	window := runeOffset(text, limit+1)
	paragraph := 0
	for i := 0; i < window; {
		j := strings.IndexByte(text[i:window], '\n')
		if j < 0 {
			break
		}
		j += i
		k := j + 1
		for k < len(text) && (text[k] == ' ' || text[k] == '\t') {
			k++
		}
		if k < len(text) && text[k] == '\n' { // a blank line starts here; the next search starts after it
			paragraph = j
			i = k + 1
		} else {
			i = j + 1
		}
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
