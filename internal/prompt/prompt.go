// Package prompt fills the templates that turn a message of a room into the prompt of a session.
package prompt

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
	"text/template"
	"unicode"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/policy"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/safetext"
)

// The templates used when neither the room nor the connector has its own.
// Every built in template starts with fixed text, and says first whether an owner wrote.
const (
	mark = "{{ if .sender.owner }}Message of an owner{{ else }}Message, not from an owner{{ end }}: "

	// .headed: .text is a reply or file headed by the built in template, and is passed on as it is.
	// An own replyPrompt or filePrompt may start with a word of a stranger, so it is headed here.
	DefaultStart = "{{ if .headed }}{{ .text }}{{ else }}" + header +
		"{{ if or .file.kind .quoted.eventId }}{{ .text }}{{ else }}{{ json .text }}{{ end }}\n" +
		"Answer with matrix_send. Without that call nobody in the room sees your answer.\n{{ end }}" +
		history

	header  = mark + "new message in {{ .room.name }} from {{ .sender.name }} (event {{ .eventId }}):\n"
	history = "matrix_history shows older messages.\n"

	DefaultFollowup = header + "{{ json .text }}\n" +
		"Answer with matrix_send. Without that call nobody in the room sees your answer.\n" + history

	answerLines = "Answer with matrix_send; set replyTo to \"{{ .eventId }}\" to quote. Without that call nobody in the room sees your answer.\n"

	DefaultReply = mark + "new reply in {{ .room.name }} from {{ .sender.name }} (event {{ .eventId }}) to " +
		"{{ if .quoted.own }}your message{{ else if .quoted.sender.name }}a message of {{ .quoted.sender.name }}{{ else }}a message{{ end }}" +
		" (event {{ .quoted.eventId }}):\n" +
		"> {{ if .quoted.withheld }}(withheld){{ else if .quoted.missing }}(cannot be read){{ else }}{{ .quoted.text }}{{ end }}\n" +
		// With a file, .text is the filled filePrompt.
		"{{ if .file.kind }}{{ .text }}{{ else }}{{ json .text }}{{ end }}\n" + answerLines

	DefaultFile = mark + "new file in {{ .room.name }} from {{ .sender.name }} (event {{ .eventId }}): " +
		"{{ .file.name }} ({{ .file.kind }}, {{ .file.type }})\n" +
		"{{ if .text }}Caption: {{ json .text }}\n{{ end }}" +
		"{{ if .file.openable }}To open it call matrix_attachment with eventId \"{{ .eventId }}\".{{ else }}You cannot open video or audio.{{ end }}\n" +
		answerLines
)

const (
	maxPrompt  = 256 << 10
	maxName    = 200
	maxQuoted  = 500
	maxEventID = 255
	maxUserID  = 255

	unknownType = "application/octet-stream"
	noSlash     = "[slash command not allowed in this room] "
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
	SenderID                    string // the Matrix user id
	Owner                       bool   // SenderID is an owner of the connector
	Quoted                      *Quoted
	File                        *File
	Allowed                     contract.Allowed
}

// Prompts are the compiled templates of one room.
type Prompts struct {
	start, followup, reply, file *template.Template
	ownReply, ownFile            bool // not the built in template
}

// Compile returns an error that names the field, for the status of the object.
func Compile(s Sources) (*Prompts, error) {
	p := &Prompts{
		ownReply: s.Reply != "" && s.Reply != DefaultReply,
		ownFile:  s.File != "" && s.File != DefaultFile,
	}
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
// does not allow.
func (p *Prompts) Fill(d Data) (start, followup string, err error) {
	safe := d.safe()
	if start, followup, err = p.render(safe); err != nil {
		return "", "", err
	}
	// What the templates give without the stranger's words shows which "/" is the owner's own.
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
		if d.Text, err = fill(p.file, d, false); err != nil {
			return "", "", fmt.Errorf("filePrompt: %w", err)
		}
	}
	if d.Quoted != nil {
		if d.Text, err = fill(p.reply, d, false); err != nil {
			return "", "", fmt.Errorf("replyPrompt: %w", err)
		}
	}
	// A reply with a file starts with what replyPrompt gives.
	headed := d.Quoted != nil && !p.ownReply || d.Quoted == nil && d.File != nil && !p.ownFile
	if start, err = fill(p.start, d, headed); err != nil {
		return "", "", fmt.Errorf("startPrompt: %w", err)
	}
	if d.File != nil || d.Quoted != nil {
		return start, d.Text, nil
	}
	if followup, err = fill(p.followup, d, false); err != nil {
		return "", "", fmt.Errorf("followupPrompt: %w", err)
	}
	return start, followup, nil
}

// safe cuts every field a stranger chose and takes the file references out of it.
func (d Data) safe() Data {
	line := func(s string, n int) string { return References(safetext.Limit(s, n), d.Allowed) }
	d.Room, d.Sender = line(d.Room, maxName), line(d.Sender, maxName)
	d.SenderID, d.EventID = line(d.SenderID, maxUserID), line(d.EventID, maxEventID)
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
	x(&d.SenderID)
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

// guard puts a note in place of the "/" of a command that the finished prompt starts with, unless
// the template itself starts with it.
func guard(prompt, own string, allowed contract.Allowed) string {
	if allowed.Slash || !policy.IsCommand(prompt) {
		return prompt
	}
	if i := policy.Visible(own); i >= 0 && own[i] == '/' {
		return prompt
	}
	at := policy.Visible(prompt)
	return noSlash + prompt[:at] + prompt[at+1:]
}

// fileEndings are the endings that make a word after "@" a file. Endings that are also common in
// addresses and names (com, pl, app, a single letter) are not among them.
var fileEndings = func() map[string]bool {
	out := map[string]bool{}
	for _, e := range strings.Fields("txt md markdown log csv tsv json jsonl yaml yml toml xml ini cfg conf env properties lock " +
		"go mod sum py js mjs cjs ts tsx jsx java kt cpp hpp cs rb rs php swift sh bash zsh sql html htm css scss vue " +
		"pdf doc docx xls xlsx ppt pptx odt ods png jpg jpeg gif webp svg heic bmp mp3 mp4 mov wav zip tar gz tgz 7z " +
		"pem key crt pub p12 kubeconfig tf tfvars tfstate db sqlite dockerfile dockerignore gitignore") {
		out["."+e] = true
	}
	return out
}()

// References puts "\" before every "@" that would make Claude Code attach a path or start a subagent, unless the room
// allows it. Claude Code (2.1.346) takes an "@" only at the start, after white space or after one
// of four full stops and marks, and drops the punctuation behind the path.
func References(s string, allowed contract.Allowed) string { return escapeAt(s, allowed, `\`) }

// escapeAt is References with the text to put before the "@".
func escapeAt(s string, allowed contract.Allowed, escape string) string {
	if allowed.At {
		return s
	}
	var b strings.Builder
	prev := ' '
	for i, r := range s {
		if r == '@' && (unicode.IsSpace(prev) || strings.ContainsRune("\u3002\u3001\uff1f\uff01", prev)) && isPath(s[i+1:]) {
			b.WriteString(escape)
		}
		b.WriteRune(r)
		if unicode.IsSpace(r) || !policy.Invisible(r) {
			prev = r
		}
	}
	return b.String()
}

// hidden is a character that the paste drops and that separates nothing. unicode.IsSpace holds
// U+0085, which Claude Code turns into a new line, and not U+FEFF, which it drops.
func hidden(r rune) bool { return policy.Invisible(r) && !unicode.IsSpace(r) }

// agentMention is how Claude Code (2.1.346) starts a subagent, apart from @"name (agent)". Both
// forms are case sensitive.
var agentMention = regexp.MustCompile(`^agent-[A-Za-z0-9_:.@-]*[A-Za-z0-9_]`)

const quotedAgent = " (agent)"

// isPath tells whether what follows an "@" acts as a file or a subagent, not as a name. A resource address with
// "://" holds a "/".
func isPath(rest string) bool {
	token, quoted := "", false
	rest = strings.TrimLeftFunc(rest, hidden)
	if after, ok := strings.CutPrefix(rest, `"`); ok {
		token, _, quoted = strings.Cut(after, `"`)
	}
	if !quoted {
		token = rest
		if end := strings.IndexFunc(token, unicode.IsSpace); end >= 0 {
			token = token[:end]
		}
	}
	// The paste drops invisible characters, so they hide nothing.
	token = strings.Map(func(r rune) rune {
		if policy.Invisible(r) {
			return -1
		}
		return r
	}, token)
	if strings.HasPrefix(token, ".") || strings.HasPrefix(token, "~") {
		return true
	}
	if quoted && len(token) > len(quotedAgent) && strings.HasSuffix(token, quotedAgent) {
		return true
	}
	if !quoted {
		if agentMention.MatchString(token) {
			return true
		}
		token = strings.TrimRightFunc(token, func(r rune) bool {
			return r != '/' && r != '_' && (r > unicode.MaxASCII || !unicode.IsLetter(r) && !unicode.IsDigit(r))
		})
		token, _, _ = strings.Cut(token, "#")
	}
	return strings.Contains(token, "/") || fileEndings[strings.ToLower(path.Ext(token))]
}

func compile(name, text, fallback string) (*template.Template, error) {
	if text == "" {
		text = fallback
	}
	t, err := template.New(name).Option("missingkey=error").Funcs(jsonFunc(contract.Allowed{})).Parse(text)
	if err != nil {
		return nil, err
	}
	// A field that does not exist shows only when the template runs.
	probe := Data{Room: "room", Sender: "sender", EventID: "$event", Text: "text", Quoted: &Quoted{}, File: &File{}}
	if _, err := fill(t, probe, false); err != nil {
		return nil, err
	}
	return t, nil
}

func fill(t *template.Template, d Data, headed bool) (string, error) {
	// json filters for what the room of this message allows.
	t, err := t.Clone()
	if err != nil {
		return "", errTemplate
	}
	t.Funcs(jsonFunc(d.Allowed))
	var q Quoted
	if d.Quoted != nil {
		q = *d.Quoted
	}
	var f File
	if d.File != nil {
		f = *d.File
	}
	var w capped
	err = t.Execute(&w, map[string]any{
		"headed":  headed,
		"room":    map[string]any{"name": d.Room},
		"sender":  map[string]any{"name": d.Sender, "id": d.SenderID, "owner": d.Owner},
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

// jsonFunc is the template function "json". It turns a line break or tab into letters, which makes
// what follows part of the word behind an "@", so the filter runs on its result too.
func jsonFunc(allowed contract.Allowed) template.FuncMap {
	return template.FuncMap{"json": func(v any) (string, error) {
		s, err := toJSON(v)
		// Two "\", so that the result stays valid JSON.
		return escapeAt(s, allowed, `\\`), err
	}}
}

func toJSON(v any) (string, error) {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil {
		return "", err
	}
	// The encoder leaves DEL and the C1 controls as they are, and Claude Code reads U+0085 as a
	// new line.
	var out strings.Builder
	for _, r := range strings.TrimSuffix(b.String(), "\n") {
		if unicode.IsControl(r) {
			fmt.Fprintf(&out, `\u%04x`, r)
		} else {
			out.WriteRune(r)
		}
	}
	return out.String(), nil
}

// capped stops a template at the size of the largest prompt.
type capped struct{ b strings.Builder }

func (c *capped) Write(p []byte) (int, error) {
	if c.b.Len()+len(p) > maxPrompt {
		return 0, errTooLarge
	}
	return c.b.Write(p)
}
