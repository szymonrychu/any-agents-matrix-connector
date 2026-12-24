package prompt

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
)

// Question is the text that posts question n of total in the room: the text, one line for each
// choice, and how to answer. With more than one question the first line starts with (n/total).
func Question(q contract.Question, n, total int) string {
	lines := make([]string, 0, len(q.Choices)+2)
	text := q.Text
	if total > 1 {
		text = fmt.Sprintf("(%d/%d) %s", n, total, text)
	}
	lines = append(lines, text)
	for i, c := range q.Choices {
		lines = append(lines, fmt.Sprintf("%d. %s", i+1, c))
	}
	if len(q.Choices) > 0 {
		if q.Multiple {
			lines = append(lines, "Reply with one or more numbers, or your own text.")
		} else {
			lines = append(lines, "Reply with a number or your own text.")
		}
	}
	return strings.Join(lines, "\n")
}

var numberList = regexp.MustCompile(`^\d+(?:[\s,;]+\d+)*$`)

// ParseAnswer turns the reply of a person into the answers of a question. A number, or with
// Multiple a list of numbers, that all name a choice gives those choices; anything else is the
// text itself, trimmed. A trailing dot or bracket after the numbers is ignored.
func ParseAnswer(q contract.Question, body string) []string {
	text := strings.TrimSpace(body)
	if len(q.Choices) == 0 {
		return []string{text}
	}
	list := strings.TrimSpace(strings.TrimRight(text, ".)"))
	if !numberList.MatchString(list) {
		return []string{text}
	}
	fields := strings.FieldsFunc(list, func(r rune) bool { return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\n' || r == '\r' })
	if len(fields) > 1 && !q.Multiple {
		return []string{text}
	}
	var picked []string
	seen := map[int]bool{}
	for _, f := range fields {
		k, err := strconv.Atoi(f)
		if err != nil || k < 1 || k > len(q.Choices) {
			return []string{text}
		}
		if !seen[k] {
			seen[k] = true
			picked = append(picked, q.Choices[k-1])
		}
	}
	return picked
}
