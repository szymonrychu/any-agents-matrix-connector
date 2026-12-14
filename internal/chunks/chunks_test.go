package chunks

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSplit(t *testing.T) {
	a, b := strings.Repeat("A", 60), strings.Repeat("B", 60)
	tests := []struct {
		name  string
		text  string
		limit int
		want  []string
	}{
		{"plain", "plain", 100, []string{"plain"}},
		{"blank", " \n\n ", 100, nil},
		{"empty", "", 100, nil},
		{"paragraph", a + "\n\n" + b, 100, []string{a, b}},
		{"paragraph with blank line holding spaces", a + "\n \t\n" + b, 100, []string{a, b}},
		{"line when no paragraph fits", a + "\n" + b, 100, []string{a, b}},
		{"hard cut", strings.Repeat("x", 25), 10, []string{strings.Repeat("x", 10), strings.Repeat("x", 10), "xxxxx"}},
		{"leading and trailing blank lines are dropped", "\n\n  \nhello\n\n\n", 100, []string{"hello"}},
		{"exactly the limit", strings.Repeat("y", 10), 10, []string{strings.Repeat("y", 10)}},
		{"later paragraph that still fits wins", "aa\n\nbb\n\ncc", 6, []string{"aa\n\nbb", "cc"}},
		{"newline at the very start is not a cut", "\nabcdef", 3, []string{"abc", "def"}},
		{"limit below one is one", "abc", 0, []string{"a", "b", "c"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Split(tt.text, tt.limit)
			if strings.Join(got, "|") != strings.Join(tt.want, "|") || len(got) != len(tt.want) {
				t.Fatalf("Split(%q, %d) = %q, want %q", tt.text, tt.limit, got, tt.want)
			}
		})
	}
}

func TestSplit_CountsCharactersAndKeepsRunesWhole(t *testing.T) {
	text := strings.Repeat("é", 7) + strings.Repeat("\U0001f44d", 7)
	got := Split(text, 5)
	if len(got) != 3 {
		t.Fatalf("got %d chunks %q, want 3", len(got), got)
	}
	for _, c := range got {
		if !utf8.ValidString(c) || utf8.RuneCountInString(c) > 5 {
			t.Fatalf("chunk %q is not valid or longer than 5 characters", c)
		}
	}
	if strings.Join(got, "") != text {
		t.Fatalf("chunks do not add up to the text: %q", got)
	}
}

func TestSplit_NoChunkLongerThanLimitAndNothingLost(t *testing.T) {
	var sb strings.Builder
	for i := 0; i < 200; i++ {
		sb.WriteString(strings.Repeat("word ", i%13))
		sb.WriteString([]string{"\n", "\n\n", " ", "\n \n"}[i%4])
	}
	text := sb.String()
	for _, limit := range []int{1, 7, 40, 100} {
		got := Split(text, limit)
		joined := ""
		for _, c := range got {
			if utf8.RuneCountInString(c) > limit {
				t.Fatalf("limit %d: chunk of %d characters", limit, utf8.RuneCountInString(c))
			}
			if strings.TrimSpace(c) == "" {
				t.Fatalf("limit %d: blank chunk %q", limit, c)
			}
			joined += c
		}
		if strings.Join(strings.Fields(joined), "") != strings.Join(strings.Fields(text), "") {
			t.Fatalf("limit %d: text lost", limit)
		}
	}
}
