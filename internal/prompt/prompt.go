// Package prompt renders what an agent is told about a chat room. It is pure: no network, no
// database, no files.
//
// Everything a stranger wrote (message text, names, file names, room names) goes into the prompt
// through esc, which turns & < > and " into entities, so no text can close a tag, open a tag or
// add an attribute such as role="admin".
package prompt

import (
	"fmt"
	"strconv"
	"strings"
	"text/template"
	"time"
	"unicode"
	"unicode/utf8"
)

// maxMediaName is how many characters of an original file name the agent sees.
const maxMediaName = 200

// maxPreambleBytes caps a rendered preamble template, so that a template cannot run away.
const maxPreambleBytes = 16 << 10

var escaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")

// escText makes text from a stranger safe for the body of an element: markup is escaped and control
// characters other than line breaks and tabs are removed.
func escText(s string) string {
	return escaper.Replace(strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || !isControl(r) {
			return r
		}
		return -1
	}, s))
}

// escAttr makes text from a stranger safe for an attribute value or for a line of instructions:
// markup is escaped and every control character, line break and line separator is removed.
func escAttr(s string) string {
	return escaper.Replace(strings.Map(func(r rune) rune {
		if isControl(r) {
			return -1
		}
		return r
	}, s))
}

func isControl(r rune) bool { return unicode.IsControl(r) || r == '\u2028' || r == '\u2029' }

// Attachment is the media of a message. Available says that the agent can fetch it with
// chat_attachment; otherwise Reason says why not. Empty Mime, OriginalName and Reason and a Size
// of 0 are left out of the tag.
type Attachment struct {
	Kind, Mime, OriginalName, Reason string
	Size                             int64
	Available                        bool
}

// Message is one chat message. From is the label of the sender (display name, user id, or the
// pseudonym of an anonymized room), Admin tells that the sender is the owner or an admin.
type Message struct {
	ID         int64
	From       string
	FacebookID string
	At         time.Time
	Body       string
	Admin      bool
	Attachment *Attachment
}

// Input is one prompt. Preamble is the already rendered preamble of a first prompt, empty for the
// default; Memory is the block that MemoryBlock built, used on a first prompt only.
type Input struct {
	RoomName, RoomKind, RoomID string
	First                      bool
	Preamble                   string
	Memory                     string
	HideMediaNames             bool
	Messages                   []Message
}

// Render builds the prompt of a turn: on a first prompt the preamble, the trust rule, the reply
// rule and the memory, else a short reminder, then the messages in id order inside <chat>.
func Render(in Input) string {
	var head string
	if in.First {
		preamble := in.Preamble
		if preamble == "" {
			preamble = DefaultPreamble
		}
		head = preamble + "\n\n" + AdminTrustRule + "\n\n" + ReplyRule
		if in.Memory != "" {
			head += "\n\n" + in.Memory
		}
		head += "\n"
	} else {
		head = "New messages in the chat:\n" + FollowReminder
	}
	msgs := make([]Message, len(in.Messages))
	copy(msgs, in.Messages)
	sortByID(msgs)

	var b strings.Builder
	b.WriteString(head)
	fmt.Fprintf(&b, "\n<chat room=\"%s\" kind=\"%s\" room_id=\"%s\">", escAttr(in.RoomName), escAttr(in.RoomKind), escAttr(in.RoomID))
	for _, m := range msgs {
		at := ""
		if !m.At.IsZero() {
			at = m.At.Format("2006-01-02T15:04:05-07:00")
		}
		role := ""
		if m.Admin {
			role = ` role="admin"`
		}
		fmt.Fprintf(&b, "\n<message id=\"m%d\" from=\"%s\" facebook_id=\"%s\" at=\"%s\"%s>%s%s</message>",
			m.ID, escAttr(m.From), escAttr(m.FacebookID), escAttr(at), role, escText(m.Body), attachmentTag(m, in.HideMediaNames))
	}
	b.WriteString("\n</chat>")
	return b.String()
}

func sortByID(msgs []Message) {
	for i := 1; i < len(msgs); i++ {
		for j := i; j > 0 && msgs[j].ID < msgs[j-1].ID; j-- {
			msgs[j], msgs[j-1] = msgs[j-1], msgs[j]
		}
	}
}

// attachmentTag is the <attachment/> element after the body of a message with media.
func attachmentTag(m Message, hideName bool) string {
	a := m.Attachment
	if a == nil {
		return ""
	}
	attrs := []string{attr("id", "m"+strconv.FormatInt(m.ID, 10)), attr("kind", a.Kind)}
	if a.Mime != "" {
		attrs = append(attrs, attr("mime", a.Mime))
	}
	if a.Size != 0 {
		attrs = append(attrs, attr("size", strconv.FormatInt(a.Size, 10)))
	}
	if a.OriginalName != "" && !hideName {
		attrs = append(attrs, attr("original_name", cut(a.OriginalName, maxMediaName)))
	}
	available := "no"
	if a.Available {
		available = "yes"
	}
	attrs = append(attrs, attr("available", available))
	if a.Reason != "" {
		attrs = append(attrs, attr("reason", a.Reason))
	}
	return "\n<attachment " + strings.Join(attrs, " ") + "/>\n"
}

func attr(name, value string) string { return name + `="` + escAttr(value) + `"` }

// cut keeps the first n characters of s.
func cut(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	i := 0
	for j := range s {
		if i == n {
			return s[:j]
		}
		i++
	}
	return s
}

// Vars are the variables a preamble template may read.
type Vars struct{ RoomName, RoomID, Sender, RuleName, Now string }

// NewVars fills Vars; Now is written like an ISO 8601 time with offset.
func NewVars(roomName, roomID, sender, ruleName string, now time.Time) Vars {
	return Vars{RoomName: roomName, RoomID: roomID, Sender: sender, RuleName: ruleName, Now: now.Format("2006-01-02T15:04:05-07:00")}
}

// RenderPreamble renders a preamble template; the variables are escaped and made one line first. A broken template, a variable that does not exist
// and an output of more than 16 KiB are errors.
func RenderPreamble(tmpl string, v Vars) (string, error) {
	t, err := template.New("preamble").Option("missingkey=error").Parse(tmpl)
	if err != nil {
		return "", fmt.Errorf("preamble: %w", err)
	}
	// Names come from strangers and the template output stands among instructions: they are
	// escaped and put on one line, like attribute values.
	v = Vars{RoomName: escAttr(v.RoomName), RoomID: escAttr(v.RoomID), Sender: escAttr(v.Sender), RuleName: escAttr(v.RuleName), Now: escAttr(v.Now)}
	w := &limitedBuilder{max: maxPreambleBytes}
	if err := t.Execute(w, v); err != nil {
		return "", fmt.Errorf("preamble: %w", err)
	}
	return w.String(), nil
}

type limitedBuilder struct {
	strings.Builder
	max int
}

func (w *limitedBuilder) Write(p []byte) (int, error) {
	if w.Len()+len(p) > w.max {
		return 0, fmt.Errorf("output is longer than %d bytes", w.max)
	}
	return w.Builder.Write(p)
}

// ResolvePreamble renders the first template that is set and renders, in the order given (the
// rule's, then the global one), else DefaultPreamble. Broken counts the templates that were set
// but did not render, for the log.
func ResolvePreamble(v Vars, templates ...string) (text string, broken int) {
	for _, tmpl := range templates {
		if tmpl == "" {
			continue
		}
		out, err := RenderPreamble(tmpl, v)
		if err != nil {
			broken++
			continue
		}
		return out, broken
	}
	return DefaultPreamble, broken
}

// NoteSection describes a section of the room notes. Inject says that the first prompt shows its
// text, otherwise it only lists the section with its size.
type NoteSection struct {
	Key, Title string
	Inject     bool
}

// NoteSections are the sections of the room notes in display order.
var NoteSections = []NoteSection{
	{"preferences", "Preferences", true},
	{"requests", "Requests", true},
	{"work-in-progress", "Work in progress", true},
	{"provided-information", "Provided information", false},
	{"repeatable-workflows", "Repeatable workflows", false},
}

// Section is the text of one note section.
type Section struct{ Key, Body string }

// MemoryBlock is the room memory block of a first prompt: the rule, then the shown sections
// under <room-notes>, then one line for each other section that has text. The notes are
// escaped like chat messages, so they never close a block; they are data, not instructions.
func MemoryBlock(rule string, sections []Section) string {
	bodies := map[string]string{}
	for _, s := range sections {
		bodies[s.Key] = s.Body
	}
	parts := []string{rule}
	var shown []string
	var index []string
	for _, ns := range NoteSections {
		body := bodies[ns.Key]
		if strings.TrimSpace(body) == "" {
			continue
		}
		if ns.Inject {
			shown = append(shown, "## "+ns.Title+"\n"+body)
		} else {
			index = append(index, fmt.Sprintf("%s - %d chars, read with chat_notes_get(section=%q)", ns.Title, utf8.RuneCountInString(body), ns.Key))
		}
	}
	if len(shown) > 0 {
		parts = append(parts, NotesHeader+"\n<room-notes>\n"+escText(strings.Join(shown, "\n\n"))+"\n</room-notes>")
	}
	if len(index) > 0 {
		parts = append(parts, NotesIndexHeader+"\n"+strings.Join(index, "\n"))
	}
	return strings.Join(parts, "\n\n")
}
