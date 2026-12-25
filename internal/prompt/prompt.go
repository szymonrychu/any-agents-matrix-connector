// Package prompt fills the templates that turn a message of a room into the prompt of a session.
package prompt

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"text/template"
	"unicode"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/policy"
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

// Fill gives both prompts for one message, without what Claude Code would act on and the room
// does not allow. A "!" is not allowed yet.
func (p *Prompts) Fill(d Data) (start, followup string, err error) {
	safe := d.safe()
	if start, followup, err = p.render(safe); err != nil {
		return "", "", err
	}
	// What the templates give without the stranger's words shows which marker is the owner's own.
	ownStart, ownFollowup, err := p.render(safe.harmless())
	if err != nil {
		ownStart, ownFollowup = "", ""
	}
	return guard(start, ownStart, d.Allowed), guard(followup, ownFollowup, d.Allowed), nil
}

// render fills the templates. A reply or a file is its own text: it is the whole later message,
// and the .text of the start prompt.
func (p *Prompts) render(d Data) (start, followup string, err error) {
	if d.File != nil {
		if d.Text, err = fill(p.file, d); err != nil {
			return "", "", fmt.Errorf("filePrompt: %w", err)
		}
	}
	if d.Quoted != nil {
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

// safe cuts every field a stranger chose and takes the file references out of it.
func (d Data) safe() Data {
	line := func(s string, n int) string { return References(safetext.Limit(s, n), d.Allowed) }
	d.Room, d.Sender = line(d.Room, maxName), line(d.Sender, maxName)
	d.Text = References(d.Text, d.Allowed)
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

// harmless is d with a stand-in for every word of a stranger.
func (d Data) harmless() Data {
	x := func(s *string) {
		if *s != "" {
			*s = "x"
		}
	}
	x(&d.Room)
	x(&d.Sender)
	x(&d.Text)
	if d.Quoted != nil {
		q := *d.Quoted
		x(&q.EventID)
		x(&q.Sender)
		x(&q.Text)
		d.Quoted = &q
	}
	if d.File != nil {
		f := *d.File
		x(&f.Name)
		x(&f.Type)
		d.File = &f
	}
	return d
}

// guard puts a note in place of the "/" of a command or the "!" that the finished prompt starts
// with, unless the template itself starts with it.
func guard(prompt, own string, allowed contract.Allowed) string {
	at := policy.Visible(prompt)
	if at < 0 {
		return prompt
	}
	var note string
	switch {
	case prompt[at] == '!':
		note = noShell
	case !allowed.Slash && policy.IsCommand(prompt):
		note = noSlash
	default:
		return prompt
	}
	if i := policy.Visible(own); i >= 0 && own[i] == prompt[at] {
		return prompt
	}
	return note + prompt[:at] + prompt[at+1:]
}

var (
	extension = regexp.MustCompile(`\.[0-9]*[A-Za-z][A-Za-z0-9]{0,7}$`)
	resource  = regexp.MustCompile(`^[A-Za-z0-9_-]+:.`)
	matrixID  = regexp.MustCompile(`^[a-z0-9._=+-]+:([A-Za-z0-9-]+\.)+[A-Za-z]{2,}(:[0-9]+)?$`)
)

// References puts "\" before every "@" that would make Claude Code attach a path, unless the room
// allows it. Claude Code (2.1.346) takes an "@" only at the start, after white space or after one
// of four full stops and marks, and drops the punctuation behind the path.
func References(s string, allowed contract.Allowed) string {
	if allowed.Files {
		return s
	}
	var b strings.Builder
	prev := ' '
	for i, r := range s {
		if r == '@' && (policy.IsSpace(prev) || strings.ContainsRune("\u3002\u3001\uff1f\uff01", prev)) && isPath(s[i+1:]) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
		// The paste into the terminal drops control characters.
		if policy.IsSpace(r) || !unicode.Is(unicode.Cc, r) {
			prev = r
		}
	}
	return b.String()
}

// isPath tells whether what follows an "@" reads as a path or an MCP resource, not as a name.
func isPath(rest string) bool {
	token, quoted := "", false
	if after, ok := strings.CutPrefix(rest, `"`); ok {
		token, _, quoted = strings.Cut(after, `"`)
	}
	if !quoted {
		token = rest
		if end := strings.IndexFunc(token, policy.IsSpace); end >= 0 {
			token = token[:end]
		}
	}
	if strings.HasPrefix(token, ".") || strings.HasPrefix(token, "~") {
		return true
	}
	if !quoted {
		token = strings.TrimRightFunc(token, func(r rune) bool {
			return r != '/' && r != '_' && (r > unicode.MaxASCII || !unicode.IsLetter(r) && !unicode.IsDigit(r))
		})
		token, _, _ = strings.Cut(token, "#")
	}
	if matrixID.MatchString(token) {
		return false
	}
	return strings.Contains(token, "/") || extension.MatchString(token) || resource.MatchString(token)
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
