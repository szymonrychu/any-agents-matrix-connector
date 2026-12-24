// Package prompt fills the templates that turn a message of a room into the prompt of a session.
package prompt

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"text/template"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/safetext"
)

// The templates used when neither the room nor the connector has its own.
const (
	DefaultStart    = DefaultFollowup + "matrix_history shows older messages.\n"
	DefaultFollowup = "New message in {{ .room.name }} from {{ .sender.name }} (event {{ .eventId }}):\n" +
		"{{ .text }}\n" +
		"Answer with matrix_send. Without that call nobody in the room sees your answer.\n"
)

const (
	maxPrompt = 256 << 10
	maxName   = 200
)

var (
	errTooLarge = errors.New("the prompt is over 256 KiB")
	errTemplate = errors.New("the template cannot be filled with this message")
)

// Data is what a template can name.
type Data struct{ Room, Sender, EventID, Text string }

// Prompts are the compiled templates of one room.
type Prompts struct{ start, followup *template.Template }

// Compile returns an error that names the field, for the status of the object. An empty template
// is the default.
func Compile(start, followup string) (*Prompts, error) {
	p := &Prompts{}
	var err error
	if p.start, err = compile("startPrompt", start, DefaultStart); err != nil {
		return nil, fmt.Errorf("startPrompt: %w", err)
	}
	if p.followup, err = compile("followupPrompt", followup, DefaultFollowup); err != nil {
		return nil, fmt.Errorf("followupPrompt: %w", err)
	}
	return p, nil
}

// Fill gives both prompts for one message.
func (p *Prompts) Fill(d Data) (start, followup string, err error) {
	if start, err = fill(p.start, d); err != nil {
		return "", "", fmt.Errorf("startPrompt: %w", err)
	}
	if followup, err = fill(p.followup, d); err != nil {
		return "", "", fmt.Errorf("followupPrompt: %w", err)
	}
	return start, followup, nil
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
	if _, err := fill(t, Data{Room: "room", Sender: "sender", EventID: "$event", Text: "text"}); err != nil {
		return nil, err
	}
	return t, nil
}

func fill(t *template.Template, d Data) (string, error) {
	var w capped
	err := t.Execute(&w, map[string]any{
		"room":    map[string]any{"name": safetext.Limit(d.Room, maxName)},
		"sender":  map[string]any{"name": safetext.Limit(d.Sender, maxName)},
		"eventId": d.EventID,
		"text":    d.Text,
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
