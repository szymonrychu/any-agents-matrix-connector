package matrix

import (
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func ev(t *testing.T, v map[string]any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func msgEvent(content map[string]any) map[string]any {
	return map[string]any{"event_id": "$e", "type": "m.room.message", "sender": alice, "origin_server_ts": 1700000000000.0, "content": content}
}

func TestParseMessage_Text(t *testing.T) {
	raw := ev(t, msgEvent(map[string]any{"msgtype": "m.text", "body": "hi", "formatted_body": "<b>hi</b>", "m.mentions": map[string]any{"user_ids": []string{bot}}}))
	m, err := ParseMessage(raw)
	if err != nil {
		t.Fatal(err)
	}
	if m.EventID != "$e" || m.Sender != alice || m.Body != "hi" || m.FormattedBody != "<b>hi</b>" || m.Media != nil || len(m.MentionIDs) != 1 ||
		!m.At.Equal(time.UnixMilli(1700000000000)) || string(m.Raw) != string(raw) {
		t.Errorf("message = %+v", m)
	}
}

func TestParseMessage_MediaMsgtypes(t *testing.T) {
	for msgtype, kind := range map[string]string{"m.image": "image", "m.file": "file", "m.video": "video", "m.audio": "audio"} {
		m, err := ParseMessage(ev(t, msgEvent(map[string]any{"msgtype": msgtype, "body": "f.bin", "url": "mxc://example.com/x",
			"info": map[string]any{"mimetype": "x/y", "size": 10, "w": 3, "h": 4}})))
		if err != nil || m.Media == nil || m.Media.Kind != kind || m.Media.URL != "mxc://example.com/x" || m.Media.Mime != "x/y" ||
			m.Media.Size != 10 || m.Media.W != 3 || m.Media.H != 4 || m.Media.Name != "f.bin" || m.Body != "" {
			t.Errorf("%s: %+v, %v", msgtype, m, err)
		}
	}
}

func TestParseMessage_WrongTypedInfoDropped(t *testing.T) {
	m, err := ParseMessage(ev(t, msgEvent(map[string]any{"msgtype": "m.image", "body": "a.png", "url": "mxc://example.com/x",
		"info": map[string]any{"mimetype": 5, "size": "big", "w": 1.5, "h": true}})))
	if err != nil || m.Media.Mime != "" || m.Media.Size != 0 || m.Media.W != 0 || m.Media.H != 0 {
		t.Errorf("%+v, %v", m.Media, err)
	}
}

func TestParseMessage_Sticker(t *testing.T) {
	raw := msgEvent(map[string]any{"body": "wave", "url": "mxc://example.com/s", "info": map[string]any{"mimetype": "image/png"}})
	raw["type"] = "m.sticker"
	m, err := ParseMessage(ev(t, raw))
	if err != nil || m.Media == nil || m.Media.Kind != "sticker" {
		t.Errorf("%+v, %v", m, err)
	}
}

func TestParseMessage_Unsupported(t *testing.T) {
	for name, content := range map[string]map[string]any{
		"encrypted file": {"msgtype": "m.file", "body": "a", "file": map[string]any{"url": "mxc://example.com/x"}},
		"location":       {"msgtype": "m.location", "body": "here", "geo_uri": "geo:1,2"},
		"notice":         {"msgtype": "m.notice", "body": "bot says"},
	} {
		m, err := ParseMessage(ev(t, msgEvent(content)))
		if !errors.Is(err, ErrUnsupported) || m.EventID != "$e" || m.Sender != alice || len(m.Raw) == 0 {
			t.Errorf("%s: %+v, %v", name, m, err)
		}
	}
}

func TestParseMessage_CaptionRule(t *testing.T) {
	m, _ := ParseMessage(ev(t, msgEvent(map[string]any{"msgtype": "m.image", "body": "look at this", "filename": "IMG.jpg", "url": "mxc://example.com/x"})))
	if m.Body != "look at this" || m.Media.Name != "IMG.jpg" {
		t.Errorf("caption: %q / %q", m.Body, m.Media.Name)
	}
	m, _ = ParseMessage(ev(t, msgEvent(map[string]any{"msgtype": "m.image", "body": "IMG.jpg", "filename": "IMG.jpg", "url": "mxc://example.com/x"})))
	if m.Body != "" || m.Media.Name != "IMG.jpg" {
		t.Errorf("same filename: %q / %q", m.Body, m.Media.Name)
	}
}

func TestParseMessage_ReplyFallbackStrippedOnlyWithRelation(t *testing.T) {
	body := "> <@a:example.com> quoted\n> more\n\nanswer"
	m, _ := ParseMessage(ev(t, msgEvent(map[string]any{"msgtype": "m.text", "body": body,
		"m.relates_to": map[string]any{"m.in_reply_to": map[string]any{"event_id": "$orig"}}})))
	if m.Body != "answer" || m.ReplyTo != "$orig" {
		t.Errorf("reply = %q to %q", m.Body, m.ReplyTo)
	}
	m, _ = ParseMessage(ev(t, msgEvent(map[string]any{"msgtype": "m.text", "body": body})))
	if m.Body != body || m.ReplyTo != "" {
		t.Errorf("quote without relation = %q", m.Body)
	}
}

func TestParseMessage_NotAMessage(t *testing.T) {
	for name, raw := range map[string]map[string]any{
		"member": {"event_id": "$e", "type": "m.room.member", "sender": alice, "content": map[string]any{}},
		"edit": msgEvent(map[string]any{"msgtype": "m.text", "body": "* x", "m.new_content": map[string]any{"body": "x"},
			"m.relates_to": map[string]any{"rel_type": "m.replace", "event_id": "$o"}}),
		"no body": msgEvent(map[string]any{"msgtype": "m.text"}),
	} {
		if _, err := ParseMessage(ev(t, raw)); !errors.Is(err, ErrNotMessage) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := ParseMessage(json.RawMessage(`not json`)); !errors.Is(err, ErrNotMessage) {
		t.Errorf("garbage: %v", err)
	}
}

func TestParseMessage_Redacted(t *testing.T) {
	raw := msgEvent(map[string]any{})
	raw["unsigned"] = map[string]any{"redacted_because": map[string]any{"type": "m.room.redaction"}}
	m, err := ParseMessage(ev(t, raw))
	if !errors.Is(err, ErrRedacted) || m.EventID != "$e" {
		t.Errorf("%+v, %v", m, err)
	}
}

func TestParseEdit(t *testing.T) {
	raw := msgEvent(map[string]any{"msgtype": "m.text", "body": "* new", "m.new_content": map[string]any{"msgtype": "m.text", "body": "new"},
		"m.relates_to": map[string]any{"rel_type": "m.replace", "event_id": "$orig"}})
	e, ok := ParseEdit(ev(t, raw))
	if !ok || e.Target != "$orig" || e.Body != "new" || e.Sender != alice || !e.At.Equal(time.UnixMilli(1700000000000)) {
		t.Errorf("edit = %+v, %v", e, ok)
	}
	if _, ok := ParseEdit(ev(t, msgEvent(map[string]any{"msgtype": "m.text", "body": "x"}))); ok {
		t.Error("a plain message is an edit")
	}
}

func TestParseRedaction(t *testing.T) {
	for name, raw := range map[string]map[string]any{
		"content":   {"event_id": "$r", "type": "m.room.redaction", "content": map[string]any{"redacts": "$t"}},
		"top level": {"event_id": "$r", "type": "m.room.redaction", "redacts": "$t", "content": map[string]any{}},
	} {
		r, ok := ParseRedaction(ev(t, raw))
		if !ok || r.Target != "$t" {
			t.Errorf("%s: %+v, %v", name, r, ok)
		}
	}
	if _, ok := ParseRedaction(ev(t, map[string]any{"type": "m.room.redaction", "content": map[string]any{}})); ok {
		t.Error("a redaction without target")
	}
}

func TestBundledEdit(t *testing.T) {
	bundled := func(sender string) json.RawMessage {
		raw := msgEvent(map[string]any{"msgtype": "m.text", "body": "orig"})
		raw["unsigned"] = map[string]any{"m.relations": map[string]any{"m.replace": map[string]any{
			"sender": sender, "origin_server_ts": 1700000005000.0,
			"content": map[string]any{"m.new_content": map[string]any{"body": "fixed"}}}}}
		return ev(t, raw)
	}
	body, at, ok := BundledEdit(bundled(alice))
	if !ok || body != "fixed" || !at.Equal(time.UnixMilli(1700000005000)) {
		t.Errorf("same sender: %q %v %v", body, at, ok)
	}
	if _, _, ok := BundledEdit(bundled("@mallory:example.com")); ok {
		t.Error("another sender's bundled edit was taken")
	}
}

func TestTruncate(t *testing.T) {
	if got := truncate("abc", 3); got != "abc" {
		t.Errorf("%q", got)
	}
	if got := truncate("abcdef", 3); got != "abc [truncated]" {
		t.Errorf("%q", got)
	}
	if got := truncate("ааааа", 2); got != "аа [truncated]" {
		t.Errorf("runes: %q", got)
	}
}
