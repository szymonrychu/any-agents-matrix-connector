package matrix

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
)

// What ParseMessage says besides a message. The Message of ErrRedacted and ErrUnsupported has
// the event id, room id (when the event names it), sender, time and raw event.
var (
	// ErrNotMessage: the event is none of m.room.message and m.sticker, or an edit, or has no body.
	ErrNotMessage = errors.New("matrix: not a message")
	// ErrRedacted: the server redacted the message, so it came without content.
	ErrRedacted = errors.New("matrix: message is redacted")
	// ErrUnsupported: a message of a type the connector does not read, or media it cannot fetch
	// (an encrypted file).
	ErrUnsupported = errors.New("matrix: unsupported content")
)

const (
	typeMessage = "m.room.message"
	typeSticker = "m.sticker"
)

var mediaKinds = map[string]string{"m.image": "image", "m.file": "file", "m.video": "video", "m.audio": "audio"}

// rawEvent is an event as the server sent it. Raw is the event itself.
type rawEvent struct {
	EventID  string          `json:"event_id"`
	RoomID   string          `json:"room_id"`
	Type     string          `json:"type"`
	Sender   string          `json:"sender"`
	StateKey *string         `json:"state_key"`
	TS       float64         `json:"origin_server_ts"`
	Content  map[string]any  `json:"content"`
	Unsigned map[string]any  `json:"unsigned"`
	Redacts  string          `json:"redacts"`
	Raw      json.RawMessage `json:"-"`
}

// cleanRaw makes an event storable: Postgres refuses a NUL in text and jsonb and bytes that are
// not UTF-8, so a \u0000 escape and invalid bytes become U+FFFD. It is the one place every
// event, and so every body, name, alias and raw event, passes before it reaches the store.
func cleanRaw(raw []byte) []byte {
	if utf8.Valid(raw) && !bytes.Contains(raw, []byte(`\u0000`)) {
		return raw
	}
	raw = bytes.ToValidUTF8(raw, []byte("\uFFFD"))
	out := make([]byte, 0, len(raw))
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' || i+1 >= len(raw) {
			out = append(out, raw[i])
			continue
		}
		if i+5 < len(raw) && raw[i+1] == 'u' && string(raw[i+2:i+6]) == "0000" {
			out = append(out, `\ufffd`...)
			i += 5
			continue
		}
		out = append(out, raw[i], raw[i+1])
		i++
	}
	return out
}

func decodeEvent(raw json.RawMessage) (rawEvent, bool) {
	raw = cleanRaw(raw)
	var e rawEvent
	if err := json.Unmarshal(raw, &e); err != nil {
		return rawEvent{}, false
	}
	e.Raw = raw
	return e, true
}

// decodeEvents drops what is not an event.
func decodeEvents(raw []json.RawMessage) []rawEvent {
	out := make([]rawEvent, 0, len(raw))
	for _, r := range raw {
		if e, ok := decodeEvent(r); ok {
			out = append(out, e)
		}
	}
	return out
}

// maxEventMS is the last millisecond of the year 9999. An origin_server_ts outside 1..maxEventMS
// is no time the code or Postgres can hold: it counts as none (the caller uses the arrival time).
const maxEventMS = 253402300799000

func (e rawEvent) at() time.Time {
	if e.TS > 0 && e.TS <= maxEventMS {
		return time.UnixMilli(int64(e.TS)).UTC()
	}
	return time.Time{}
}

func (e rawEvent) membership() string {
	m, _ := e.Content["membership"].(string)
	return m
}

func (e rawEvent) isMessage() bool { return e.Type == typeMessage || e.Type == typeSticker }

func str(m map[string]any, key string) (string, bool) {
	s, ok := m[key].(string)
	return s, ok
}

func sub(m map[string]any, key string) map[string]any {
	s, _ := m[key].(map[string]any)
	return s
}

// integer reads a JSON number that is a whole number; a string, a bool or a fraction is none.
func integer(v any) int64 {
	f, ok := v.(float64)
	if !ok || f != math.Trunc(f) || math.Abs(f) > 1<<53 {
		return 0
	}
	return int64(f)
}

func (e rawEvent) replaces() bool {
	return str2(sub(e.Content, "m.relates_to"), "rel_type") == "m.replace"
}

func str2(m map[string]any, key string) string { s, _ := str(m, key); return s }

// ParseMessage reads an m.room.message or m.sticker. It does not know whose message it is: the
// caller leaves out the bot's own and the bridge's. The error says why there is no message to
// store, see ErrNotMessage, ErrRedacted and ErrUnsupported.
func ParseMessage(raw json.RawMessage) (contract.Message, error) {
	e, ok := decodeEvent(raw)
	if !ok {
		return contract.Message{}, ErrNotMessage
	}
	m := contract.Message{EventID: e.EventID, RoomID: e.RoomID, Sender: e.Sender, At: e.at(), Raw: e.Raw}
	if !e.isMessage() || e.replaces() {
		return m, ErrNotMessage
	}
	body, ok := str(e.Content, "body")
	if !ok {
		if sub(e.Unsigned, "redacted_because") != nil {
			return m, ErrRedacted
		}
		return m, ErrNotMessage
	}
	relates := sub(e.Content, "m.relates_to")
	if reply := sub(relates, "m.in_reply_to"); reply != nil {
		m.ReplyTo, _ = str(reply, "event_id")
		body = stripReplyFallback(body)
	}
	msgtype, _ := str(e.Content, "msgtype")
	switch {
	case e.Type == typeSticker || mediaKinds[msgtype] != "":
		kind := "sticker"
		if e.Type != typeSticker {
			kind = mediaKinds[msgtype]
		}
		var media *contract.Media
		body, media = parseMedia(e.Content, kind, body)
		if media == nil {
			return m, ErrUnsupported
		}
		m.Media = media
	case msgtype != "m.text" && msgtype != "m.emote":
		return m, ErrUnsupported
	}
	m.Body = body
	m.FormattedBody, _ = str(e.Content, "formatted_body")
	if ids, ok := sub(e.Content, "m.mentions")["user_ids"].([]any); ok {
		for _, id := range ids {
			if s, ok := id.(string); ok {
				m.MentionIDs = append(m.MentionIDs, s)
			}
		}
	}
	return m, nil
}

// parseMedia returns the caption and the media of a media event; none without a plain url (an
// encrypted file has a file object instead). Caption rule of Matrix 1.10: a filename that differs
// from body makes body the caption, else body is the file name.
func parseMedia(content map[string]any, kind, body string) (string, *contract.Media) {
	url, ok := str(content, "url")
	if !ok {
		return "", nil
	}
	caption, name := "", body
	if filename, ok := str(content, "filename"); ok && filename != body {
		caption, name = body, filename
	}
	info := sub(content, "info")
	mime, _ := str(info, "mimetype")
	return caption, &contract.Media{
		Kind: kind, URL: url, Mime: mime, Name: name,
		Size: integer(info["size"]), W: int(integer(info["w"])), H: int(integer(info["h"])),
	}
}

// stripReplyFallback drops the quote a client puts in front of a reply: the leading lines that
// start with ">" and one blank line after them.
func stripReplyFallback(body string) string {
	lines := strings.Split(body, "\n")
	i := 0
	for i < len(lines) && strings.HasPrefix(lines[i], ">") {
		i++
	}
	if i == 0 {
		return body
	}
	if i < len(lines) && lines[i] == "" {
		i++
	}
	return strings.Join(lines[i:], "\n")
}

// Edit is an m.replace event: the new text of Target.
type Edit struct {
	EventID, RoomID, Sender, Target, Body string
	At                                    time.Time
}

func newBody(content map[string]any) (string, bool) {
	return str(sub(content, "m.new_content"), "body")
}

// ParseEdit reads an edit; false when the event is none.
func ParseEdit(raw json.RawMessage) (Edit, bool) {
	e, ok := decodeEvent(raw)
	if !ok || !e.isMessage() || !e.replaces() {
		return Edit{}, false
	}
	target, ok := str(sub(e.Content, "m.relates_to"), "event_id")
	body, ok2 := newBody(e.Content)
	if !ok || !ok2 {
		return Edit{}, false
	}
	return Edit{EventID: e.EventID, RoomID: e.RoomID, Sender: e.Sender, Target: target, Body: body, At: e.at()}, true
}

// BundledEdit returns the latest edit the server put into the event (unsigned m.relations
// m.replace), when the original sender made it.
func BundledEdit(raw json.RawMessage) (body string, at time.Time, ok bool) {
	e, found := decodeEvent(raw)
	if !found {
		return "", time.Time{}, false
	}
	r := sub(sub(e.Unsigned, "m.relations"), "m.replace")
	if r == nil || str2(r, "sender") != e.Sender {
		return "", time.Time{}, false
	}
	body, ok = newBody(sub(r, "content"))
	ts := integer(r["origin_server_ts"])
	if !ok || ts <= 0 || ts > maxEventMS {
		return "", time.Time{}, false
	}
	return body, time.UnixMilli(ts).UTC(), true
}

// Redaction is an m.room.redaction of Target.
type Redaction struct{ EventID, Target string }

// ParseRedaction reads a redaction; the target is in the content, or on top level in old room versions.
func ParseRedaction(raw json.RawMessage) (Redaction, bool) {
	e, ok := decodeEvent(raw)
	if !ok || e.Type != "m.room.redaction" {
		return Redaction{}, false
	}
	target, ok := str(e.Content, "redacts")
	if !ok {
		target = e.Redacts
	}
	return Redaction{EventID: e.EventID, Target: target}, target != ""
}

// truncate cuts a text to max characters and marks the cut.
func truncate(body string, max int) string {
	r := []rune(body)
	if len(r) <= max {
		return body
	}
	return string(r[:max]) + " [truncated]"
}
