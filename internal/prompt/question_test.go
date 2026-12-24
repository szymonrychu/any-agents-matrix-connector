package prompt

import (
	"reflect"
	"testing"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
)

func TestQuestion(t *testing.T) {
	tests := []struct {
		name   string
		q      contract.Question
		n, tot int
		want   string
	}{
		{"choices", contract.Question{Text: "Which colour?", Choices: []string{"red", "blue"}}, 1, 1,
			"Which colour?\n1. red\n2. blue\nReply with a number or your own text."},
		{"multiple", contract.Question{Text: "Which colours?", Choices: []string{"red", "blue"}, Multiple: true}, 1, 1,
			"Which colours?\n1. red\n2. blue\nReply with one or more numbers, or your own text."},
		{"no choices has no last line", contract.Question{Text: "Your name?"}, 1, 1, "Your name?"},
		{"counter with several questions", contract.Question{Text: "Which colour?", Choices: []string{"red"}}, 2, 3,
			"(2/3) Which colour?\n1. red\nReply with a number or your own text."},
		{"counter without choices", contract.Question{Text: "Why?"}, 1, 2, "(1/2) Why?"},
		{"no counter for one question", contract.Question{Text: "Why?"}, 1, 1, "Why?"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Question(tt.q, tt.n, tt.tot); got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestParseAnswer(t *testing.T) {
	choices := []string{"red", "blue", "green"}
	single := contract.Question{Text: "?", Choices: choices}
	multi := contract.Question{Text: "?", Choices: choices, Multiple: true}
	tests := []struct {
		name string
		q    contract.Question
		body string
		want []string
	}{
		{"number picks the choice", single, "2", []string{"blue"}},
		{"spaces and a dot", single, " 2. ", []string{"blue"}},
		{"one number when multiple", multi, "2", []string{"blue"}},
		{"several numbers when multiple", multi, "1, 3", []string{"red", "green"}},
		{"several numbers by space", multi, "3 1", []string{"green", "red"}},
		{"a repeated number counts once", multi, "1,1", []string{"red"}},
		{"several numbers when not multiple are free text", single, "1, 3", []string{"1, 3"}},
		{"number out of range is free text", single, "7", []string{"7"}},
		{"zero is free text", single, "0", []string{"0"}},
		{"one number out of several is free text when multiple", multi, "1, 7", []string{"1, 7"}},
		{"text with a number is itself", single, "blue please", []string{"blue please"}},
		{"free text is trimmed", single, "  blue please\n", []string{"blue please"}},
		{"no choices keeps a number as text", contract.Question{Text: "?"}, "2", []string{"2"}},
		{"no choices keeps text", contract.Question{Text: "?"}, " my name ", []string{"my name"}},
		{"a number far too long is free text", single, "99999999999999999999999", []string{"99999999999999999999999"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ParseAnswer(tt.q, tt.body); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("ParseAnswer(%q) = %q, want %q", tt.body, got, tt.want)
			}
		})
	}
}
