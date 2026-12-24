package prompt_test

import (
	"testing"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/prompt"
)

func fill(t *testing.T, start, followup, text string) (string, string) {
	t.Helper()
	p, err := prompt.Compile(start, followup)
	if err != nil {
		t.Fatal(err)
	}
	s, f, err := p.Fill(prompt.Data{Room: "Family", Sender: "Alice Example", EventID: "$e1", Text: text})
	if err != nil {
		t.Fatal(err)
	}
	return s, f
}

func TestDefaultPrompts(t *testing.T) {
	start, followup := fill(t, "", "", "hi")
	want := "New message in Family from Alice Example (event $e1):\nhi\n" +
		"Answer with matrix_send. Without that call nobody in the room sees your answer.\n"
	if followup != want {
		t.Errorf("followup = %q, want %q", followup, want)
	}
	if want += "matrix_history shows older messages.\n"; start != want {
		t.Errorf("start = %q, want %q", start, want)
	}
}

func TestOwnTemplate(t *testing.T) {
	start, _ := fill(t, "{{ .sender.name }}: {{ json .text }}", "", "a\nb")
	if want := `Alice Example: "a\nb"`; start != want {
		t.Errorf("start = %q, want %q", start, want)
	}
	if _, err := prompt.Compile("{{ .nope }}", ""); err == nil {
		t.Error("a template with an unknown field compiled")
	}
}
