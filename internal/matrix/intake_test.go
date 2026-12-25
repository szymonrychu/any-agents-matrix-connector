package matrix

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
)

func TestIgnoredSenders(t *testing.T) {
	const self, other = "@self:example.com", "@mallory:example.com"
	for name, sender := range map[string]string{"the bot": bot, "a self id": self, "a bridge bot": bridge, "not allowed": other} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.con.SelfIDs, r.con.BotIDs = []string{self}, []string{bridge}
			r.restart()
			for _, user := range []string{self, bridge, other} {
				r.f.SetMember(roomA, user, "join", "Someone")
			}
			// The bot and its other shapes stay ignored even when the list names them.
			r.object("owner", roomA, "chat", func(o *contract.Room) { o.AllowedSenders = []string{alice, bot, self, bridge} })
			r.once()
			r.f.Post(roomA, sender, text("no"))
			r.once()
			r.want("chat", "")
			r.say("yes")
			r.once()
			r.want("chat", "yes")
		})
	}
}

func TestMentionTrigger(t *testing.T) {
	r := newRig(t)
	r.object("owner", roomA, "chat", func(o *contract.Room) { o.MentionOnly = true })
	r.once()
	r.say("to nobody")
	r.f.Post(roomA, alice, map[string]any{"msgtype": "m.text", "body": "to the bot", "m.mentions": map[string]any{"user_ids": []string{bot}}})
	r.once()
	r.want("chat", "to the bot")
}

func TestAttachmentText(t *testing.T) {
	tests := map[string]struct {
		content map[string]any
		want    []string
	}{
		"PNG without caption": {
			map[string]any{"msgtype": "m.image", "body": "cat.png", "url": "mxc://example.com/1", "info": map[string]any{"mimetype": "image/png"}},
			[]string{"cat.png", "image/png", "matrix_attachment with eventId"},
		},
		"PDF with caption": {
			map[string]any{"msgtype": "m.file", "body": "the bill", "filename": "bill.pdf", "url": "mxc://example.com/2", "info": map[string]any{"mimetype": "application/pdf"}},
			[]string{"bill.pdf", "application/pdf", "Caption: the bill", "matrix_attachment with eventId"},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.object("owner", roomA, "chat", func(o *contract.Room) { o.StartPrompt = "{{ .text }}" })
			r.once()
			r.f.Post(roomA, alice, tt.content)
			r.once()
			got := r.posted("chat")
			if len(got) != 1 {
				t.Fatalf("posted = %+v", got)
			}
			for _, want := range tt.want {
				if !strings.Contains(got[0].Text, want) {
					t.Errorf("text %q does not hold %q", got[0].Text, want)
				}
			}
		})
	}
}

func TestMessageID(t *testing.T) {
	long := strings.Repeat("a", 200)
	sum := func(s string) string {
		h := sha256.Sum256([]byte(s))
		return hex.EncodeToString(h[:])
	}
	for in, want := range map[string]string{"$abc-_1": "abc-_1", "$a/b+c": sum("a/b+c"), "$" + long: sum(long)} {
		if got := MessageID(in); got != want {
			t.Errorf("MessageID(%q) = %q, want %q", in, got, want)
		}
	}
}
