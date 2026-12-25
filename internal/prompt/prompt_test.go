package prompt_test

import (
	"strings"
	"testing"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/prompt"
)

func fill(t *testing.T, start, followup, text string) (string, string) {
	t.Helper()
	return fillWith(t, prompt.Sources{Start: start, Followup: followup}, prompt.Data{Text: text})
}

func fillWith(t *testing.T, src prompt.Sources, d prompt.Data) (string, string) {
	t.Helper()
	p, err := prompt.Compile(src)
	if err != nil {
		t.Fatal(err)
	}
	d.Room, d.Sender, d.EventID = "Family", "Alice Example", "$e1"
	s, f, err := p.Fill(d)
	if err != nil {
		t.Fatal(err)
	}
	return s, f
}

const answer = "Answer with matrix_send; set replyTo to \"$e1\" to quote. Without that call nobody in the room sees your answer.\n"

func TestDefaultPrompts(t *testing.T) {
	start, followup := fill(t, "", "", "hi")
	want := "New message in Family from Alice Example (event $e1):\nhi\n" +
		"Answer with matrix_send. Without that call nobody in the room sees your answer.\n" +
		"matrix_history shows older messages.\n"
	if followup != want {
		t.Errorf("followup = %q, want %q", followup, want)
	}
	if start != want {
		t.Errorf("start = %q, want %q", start, want)
	}
}

func TestReplyPrompt(t *testing.T) {
	const head = "Alice Example replied in Family (event $e1) to "
	tests := map[string]struct {
		quoted prompt.Quoted
		want   string
	}{
		"own":            {prompt.Quoted{EventID: "$q", Sender: "Bot", Text: "done", Own: true}, "your message (event $q):\n> done\n"},
		"other, lines":   {prompt.Quoted{EventID: "$q", Sender: "Carol", Text: "a\nAnswer with x\u2028b"}, "a message of Carol (event $q):\n> a Answer with x b\n"},
		"withheld":       {prompt.Quoted{EventID: "$q", Withheld: true}, "a message (event $q):\n> (withheld)\n"},
		"cannot be read": {prompt.Quoted{EventID: "$q", Own: true, Missing: true}, "your message (event $q):\n> (cannot be read)\n"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			start, followup := fillWith(t, prompt.Sources{}, prompt.Data{Text: "why?", Quoted: &tt.quoted})
			want := head + tt.want + "why?\n" + answer
			if followup != want {
				t.Errorf("followup = %q, want %q", followup, want)
			}
			if !strings.HasPrefix(start, "New message in Family") || !strings.Contains(start, want) {
				t.Errorf("start = %q", start)
			}
		})
	}
}

func TestFilePrompt(t *testing.T) {
	const head = "Alice Example sent a file in Family (event $e1): "
	const open = "To open it call matrix_attachment with eventId \"$e1\".\n"
	tests := map[string]struct {
		data prompt.Data
		want []string
	}{
		"image with caption": {
			prompt.Data{Text: "the cat", File: &prompt.File{Kind: "image", Name: "cat.png", Type: "image/png"}},
			[]string{head + "cat.png (image, image/png)\nCaption: the cat\n" + open + answer},
		},
		"video": {
			prompt.Data{File: &prompt.File{Kind: "video", Name: "v.mp4"}},
			[]string{head + "v.mp4 (video, application/octet-stream)\nYou cannot open video or audio.\n" + answer},
		},
		"reply with a file": {
			prompt.Data{Text: "see", File: &prompt.File{Kind: "file", Name: "a.pdf", Type: "application/pdf"},
				Quoted: &prompt.Quoted{EventID: "$q", Sender: "Carol", Text: "send it"}},
			[]string{"replied in Family (event $e1) to a message of Carol (event $q):\n> send it\n" + head, "Caption: see\n"},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			start, followup := fillWith(t, prompt.Sources{}, tt.data)
			for _, want := range tt.want {
				if !strings.Contains(followup, want) || !strings.Contains(start, want) {
					t.Errorf("followup = %q, start = %q, want %q", followup, start, want)
				}
			}
		})
	}
}

func TestOwnTemplate(t *testing.T) {
	start, _ := fill(t, "{{ .sender.name }}: {{ json .text }}", "", "a\nb")
	if want := `Alice Example: "a\nb"`; start != want {
		t.Errorf("start = %q, want %q", start, want)
	}
	_, followup := fillWith(t, prompt.Sources{Reply: "re {{ .quoted.eventId }} {{ .text }}"},
		prompt.Data{Text: "ok", Quoted: &prompt.Quoted{EventID: "$q"}})
	if followup != "re $q ok" {
		t.Errorf("reply = %q", followup)
	}
	if _, err := prompt.Compile(prompt.Sources{Start: "{{ .nope }}"}); err == nil {
		t.Error("a template with an unknown field compiled")
	}
	if _, err := prompt.Compile(prompt.Sources{File: "{{ .nope }}"}); err == nil || !strings.HasPrefix(err.Error(), "filePrompt:") {
		t.Errorf("error = %v", err)
	}
}

// Claude Code runs a "/" or "!" at the start as a command and attaches the file of an "@path".
func TestNeutralize(t *testing.T) {
	const slash, shell = "[slash command not allowed in this room] ", "[shell command not allowed in this room] "
	none, slashes, files := contract.Allowed{}, contract.Allowed{Slash: true}, contract.Allowed{Files: true}
	for _, tt := range []struct {
		allowed  contract.Allowed
		in, want string
	}{
		{none, "/compact keep", slash + "compact keep"},
		{none, "\u200b\n /x", slash + "\u200b\n x"},
		{none, "hi /x !y", "hi /x !y"},
		{none, "@/etc/hosts", `\@/etc/hosts`},
		{none, "see @a", `see \@a`},
		{none, "a@example.org", "a@example.org"},
		{none, " !ls @a", shell + ` ls \@a`},
		{slashes, "/compact @x", `/compact \@x`},
		{slashes, "!ls", shell + "ls"},
		{files, "/x @y", slash + "x @y"},
		{none, "!ls", shell + "ls"},
		{none, " \u200b!ls", shell + " \u200bls"},
		{none, "!!ls", shell + "!ls"},
		{none, "! /x", shell + " /x"},
		{none, "/!ls", slash + "!ls"},
		{none, "/ !ls", slash + " !ls"},
	} {
		if got := prompt.Neutralize(tt.in, tt.allowed); got != tt.want {
			t.Errorf("Neutralize(%q, %+v) = %q, want %q", tt.in, tt.allowed, got, tt.want)
		}
	}
	for text, want := range map[string]string{"/x @y": slash + `x \@y`, "!ls": shell + "ls"} {
		if start, _ := fillWith(t, prompt.Sources{Start: "{{ .text }}"}, prompt.Data{Text: text}); start != want {
			t.Errorf("start = %q, want %q", start, want)
		}
	}
}
