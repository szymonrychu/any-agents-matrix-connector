// Package prompt fills the templates that turn a message of a room into the prompt of a session.
package prompt

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"text/template"
	"unicode"
	"unicode/utf8"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/safetext"
)

// The templates used when neither the room nor the connector has its own.
const (
	DefaultStart    = DefaultFollowup
	DefaultFollowup = "New message in {{ .room.name }} from {{ .sender.name }} (event {{ .eventId }}):\n" +
		"{{ .text }}\n" +
		"Answer with matrix_send. Without that call nobody in the room sees your answer.\n" +
		"matrix_history shows older messages.\n"

	answerLines = "Answer with matrix_send; set replyTo to \"{{ .eventId }}\" to quote. Without that call nobody in the room sees your answer.\n"

	DefaultReply = "{{ .sender.name }} replied in {{ .room.name }} (event {{ .eventId }}) to " +
		"{{ if .quoted.own }}your message{{ else if .quoted.sender.name }}a message of {{ .quoted.sender.name }}{{ else }}a message{{ end }}" +
		" (event {{ .quoted.eventId }}):\n" +
		"> {{ if .quoted.withheld }}(withheld){{ else if .quoted.missing }}(cannot be read){{ else }}{{ .quoted.text }}{{ end }}\n" +
		"{{ .text }}\n" + answerLines

	DefaultFile = "{{ .sender.name }} sent a file in {{ .room.name }} (event {{ .eventId }}): " +
		"{{ .file.name }} ({{ .file.kind }}, {{ .file.type }})\n" +
		"{{ if .text }}Caption: {{ .text }}\n{{ end }}" +
		"{{ if .file.openable }}To open it call matrix_attachment with eventId \"{{ .eventId }}\".{{ else }}You cannot open video or audio.{{ end }}\n" +
		answerLines
)

const (
	maxPrompt  = 256 << 10
	maxName    = 200
	maxQuoted  = 500
	maxEventID = 255

	unknownType = "application/octet-stream"
	noSlash     = "[slash command not allowed in this room] "
	noShell     = "[shell command not allowed in this room] "
)

var (
	errTooLarge = errors.New("the prompt is over 256 KiB")
	errTemplate = errors.New("the template cannot be filled with this message")
)

// Sources are the templates of one room as written; an empty one is the default.
type Sources struct{ Start, Followup, Reply, File string }

// Quoted is the message a reply answers.
type Quoted struct {
	EventID, Sender, Text  string // Sender is a display name
	Own, Withheld, Missing bool
}

// File is the file of a message.
type File struct{ Kind, Name, Type string }

// Data is what a template can name.
type Data struct {
	Room, Sender, EventID, Text string
	Quoted                      *Quoted
	File                        *File
	Allowed                     contract.Allowed
}

// Prompts are the compiled templates of one room.
type Prompts struct{ start, followup, reply, file *template.Template }

// Compile returns an error that names the field, for the status of the object.
func Compile(s Sources) (*Prompts, error) {
	p := &Prompts{}
	for _, t := range []struct {
		to                   **template.Template
		name, text, fallback string
	}{
		{&p.start, "startPrompt", s.Start, DefaultStart},
		{&p.followup, "followupPrompt", s.Followup, DefaultFollowup},
		{&p.reply, "replyPrompt", s.Reply, DefaultReply},
		{&p.file, "filePrompt", s.File, DefaultFile},
	} {
		var err error
		if *t.to, err = compile(t.name, t.text, t.fallback); err != nil {
			return nil, fmt.Errorf("%s: %w", t.name, err)
		}
	}
	return p, nil
}

// Fill gives both prompts for one message. A reply or a file is its own text: it is the whole
// later message, and the .text of the start prompt.
func (p *Prompts) Fill(d Data) (start, followup string, err error) {
	d = d.safe()
	switch {
	case d.File != nil && d.Quoted != nil:
		if d.Text, err = fill(p.file, d); err != nil {
			return "", "", fmt.Errorf("filePrompt: %w", err)
		}
		if d.Text, err = fill(p.reply, d); err != nil {
			return "", "", fmt.Errorf("replyPrompt: %w", err)
		}
	case d.File != nil:
		if d.Text, err = fill(p.file, d); err != nil {
			return "", "", fmt.Errorf("filePrompt: %w", err)
		}
	case d.Quoted != nil:
		if d.Text, err = fill(p.reply, d); err != nil {
			return "", "", fmt.Errorf("replyPrompt: %w", err)
		}
	}
	if start, err = fill(p.start, d); err != nil {
		return "", "", fmt.Errorf("startPrompt: %w", err)
	}
	if d.File != nil || d.Quoted != nil {
		return start, d.Text, nil
	}
	if followup, err = fill(p.followup, d); err != nil {
		return "", "", fmt.Errorf("followupPrompt: %w", err)
	}
	return start, followup, nil
}

// safe cuts and disarms every field a stranger chose.
func (d Data) safe() Data {
	line := func(s string, n int) string { return Neutralize(safetext.Limit(s, n), d.Allowed) }
	d.Room, d.Sender = line(d.Room, maxName), line(d.Sender, maxName)
	d.Text = Neutralize(d.Text, d.Allowed)
	if d.Quoted != nil {
		q := *d.Quoted
		q.EventID, q.Sender, q.Text = line(q.EventID, maxEventID), line(q.Sender, maxName), line(q.Text, maxQuoted)
		d.Quoted = &q
	}
	if d.File != nil {
		f := *d.File
		if f.Type == "" {
			f.Type = unknownType
		}
		f.Kind, f.Name, f.Type = line(f.Kind, maxName), line(f.Name, maxName), line(f.Type, maxName)
		d.File = &f
	}
	return d
}

// Neutralize takes from a text what Claude Code would act on and the room does not allow: a "/" or
// "!" at the start, also behind white space and invisible characters, and "@path". A "!" is not
// allowed yet.
func Neutralize(s string, allowed contract.Allowed) string {
	at := strings.IndexFunc(s, func(r rune) bool {
		return !unicode.IsSpace(r) && !unicode.Is(unicode.Cc, r) && !unicode.Is(unicode.Cf, r)
	})
	if at >= 0 {
		switch {
		case s[at] == '/' && !allowed.Slash:
			s = noSlash + s[:at] + s[at+1:]
		case s[at] == '!':
			s = noShell + s[:at] + s[at+1:]
		}
	}
	if allowed.Files {
		return s
	}
	var b strings.Builder
	prev := utf8.RuneError
	for _, r := range s {
		if r == '@' && !unicode.IsLetter(prev) && !unicode.IsDigit(prev) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
		prev = r
	}
	return b.String()
}

func compile(name, text, fallback string) (*template.Template, error) {
	if text == "" {
		text = fallback
	}
	t, err := template.New(name).Option("missingkey=error").Funcs(template.FuncMap{"json": toJSON}).Parse(text)
	if err != nil {
		return nil, err
	}
	// A field that does not exist shows only when the template runs.
	probe := Data{Room: "room", Sender: "sender", EventID: "$event", Text: "text", Quoted: &Quoted{}, File: &File{}}
	if _, err := fill(t, probe); err != nil {
		return nil, err
	}
	return t, nil
}

func fill(t *template.Template, d Data) (string, error) {
	var q Quoted
	if d.Quoted != nil {
		q = *d.Quoted
	}
	var f File
	if d.File != nil {
		f = *d.File
	}
	var w capped
	err := t.Execute(&w, map[string]any{
		"room":    map[string]any{"name": d.Room},
		"sender":  map[string]any{"name": d.Sender},
		"eventId": d.EventID,
		"text":    d.Text,
		"quoted": map[string]any{
			"eventId": q.EventID, "sender": map[string]any{"name": q.Sender}, "text": q.Text,
			"own": q.Own, "withheld": q.Withheld, "missing": q.Missing,
		},
		"file": map[string]any{
			"kind": f.Kind, "name": f.Name, "type": f.Type,
			"openable": d.File != nil && f.Kind != "video" && f.Kind != "audio",
		},
	})
	if err != nil {
		if errors.Is(err, errTooLarge) {
			return "", errTooLarge
		}
		// The text of Go's error may quote the message.
		return "", errTemplate
	}
	return w.b.String(), nil
}

func toJSON(v any) (string, error) {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimSuffix(b.String(), "\n"), nil
}

// capped stops a template at the size of the largest prompt.
type capped struct{ b strings.Builder }

func (c *capped) Write(p []byte) (int, error) {
	if c.b.Len()+len(p) > maxPrompt {
		return 0, errTooLarge
	}
	return c.b.Write(p)
}
