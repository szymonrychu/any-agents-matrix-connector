package matrix

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"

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

func replyContent(to, body string) map[string]any {
	return map[string]any{"msgtype": "m.text", "body": body, "m.relates_to": map[string]any{"m.in_reply_to": map[string]any{"event_id": to}}}
}

// texts are the whole later messages that reached the pool.
func (r *rig) texts() []string {
	var out []string
	for _, m := range r.posted("chat") {
		out = append(out, m.FollowupText)
	}
	return out
}

func mentionRoom(r *rig, words ...string) {
	r.object("owner", roomA, "chat", func(o *contract.Room) { o.MentionOnly, o.MentionWords = true, words })
}

func TestMentionTrigger(t *testing.T) {
	r := newRig(t)
	mentionRoom(r)
	r.once()
	own := r.f.Post(roomA, bot, text("done"))
	other := r.say("to nobody")
	r.f.Post(roomA, alice, map[string]any{"msgtype": "m.text", "body": "by mention", "m.mentions": map[string]any{"user_ids": []string{bot}}})
	r.say("by name, Bot")
	r.f.Post(roomA, alice, replyContent(own, "by reply"))
	r.f.Post(roomA, alice, replyContent(other, "to alice"))
	r.once()
	mentionRoom(r, "robot")
	r.say("by word, robot")
	r.once()
	got := r.texts()
	want := []string{"by mention", "by name", "by reply", "by word"}
	if len(got) != len(want) {
		t.Fatalf("posted %q", got)
	}
	for i := range want {
		if !strings.Contains(got[i], want[i]) {
			t.Errorf("message %d = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestQuotedFallbackDoesNotCount(t *testing.T) {
	r := newRig(t)
	mentionRoom(r)
	r.once()
	content := replyContent(r.say("first"), "agreed")
	content["format"] = "org.matrix.custom.html"
	content["formatted_body"] = `<mx-reply><blockquote><a href="https://matrix.to/#/` + bot + `">them</a></blockquote></mx-reply>agreed`
	r.f.Post(roomA, alice, content)
	r.once()
	if got := r.texts(); len(got) != 0 {
		t.Errorf("posted %q", got)
	}
}

func TestGoneQuotedEventFallsBackToMentions(t *testing.T) {
	r := newRig(t)
	mentionRoom(r, "robot")
	r.once()
	content := replyContent("$gone:example.com", "why?")
	content["m.mentions"] = map[string]any{"user_ids": []string{bot}}
	r.f.Post(roomA, alice, content)
	r.once()
	if got := r.texts(); len(got) != 1 || !strings.Contains(got[0], "your message") || !strings.Contains(got[0], "(cannot be read)") {
		t.Errorf("posted %q", got)
	}
}

func TestQuotedStrangerIsWithheld(t *testing.T) {
	const stranger = "@mallory:example.com"
	r := newRig(t)
	r.f.SetMember(roomA, stranger, "join", "Mallory Example")
	r.object("owner", roomA, "chat", func(o *contract.Room) { o.AllowedSenders = []string{alice} })
	r.once()
	r.f.Post(roomA, alice, replyContent(r.f.Post(roomA, stranger, text("hidden words")), "what is that?"))
	r.once()
	got := r.texts()
	if len(got) != 1 || !strings.Contains(got[0], "(withheld)") || strings.Contains(got[0], "hidden words") || strings.Contains(got[0], "Mallory") {
		t.Errorf("posted %q", got)
	}
}

func TestReplyIsKeptWhileTheQuotedEventFails(t *testing.T) {
	r := newRig(t)
	r.f.AddRoom(roomB, nil, map[string]string{bot: "Bot", alice: "Alice Example"})
	r.pool("other", "other-token")
	r.object("a", roomA, "chat")
	r.object("b", roomB, "other")
	r.once()
	first := r.say("first")
	r.once()
	for range 5 { // every try of one call
		r.f.FailNext("/event/", 502, 0)
	}
	r.f.Post(roomA, alice, replyContent(first, "why?"))
	r.f.Post(roomB, alice, text("there"))
	r.once()
	r.want("other", "there")
	if got := r.texts(); len(got) != 1 {
		t.Fatalf("posted while the quoted message could not be read: %q", got)
	}
	r.once()
	r.once()
	if got := r.texts(); len(got) != 2 || !strings.Contains(got[1], "> first\n\"why?\"") {
		t.Errorf("posted %q", got)
	}
}

// A quoted event that always fails holds its room for five minutes, not for good, however many
// replies meet it.
func TestUnreadableQuotedEventIsGivenUp(t *testing.T) {
	r := newRig(t)
	r.object("owner", roomA, "chat")
	r.once()
	first := r.say("first")
	second := r.say("second")
	r.once()
	for range 40 {
		r.f.FailNext("/event/"+first, 500, 0)
	}
	for _, reply := range [][2]string{{first, "why 1"}, {second, "readable"}, {first, "why 2"}, {first, "why 3"}} {
		r.f.Post(roomA, alice, replyContent(reply[0], reply[1]))
	}
	r.say("after")
	r.once()
	r.clock = r.clock.Add(4 * time.Minute)
	r.once()
	if got := r.texts(); len(got) != 2 {
		t.Fatalf("posted within the five minutes: %q", got)
	}
	r.clock = r.clock.Add(2 * time.Minute)
	r.once()
	got := r.texts()
	want := []string{"first", "second", "why 1", "readable", "why 2", "why 3", "after"}
	if len(got) != len(want) {
		t.Fatalf("posted %q", got)
	}
	for i := range want {
		if !strings.Contains(got[i], "\n\""+want[i]+"\"\n") || strings.Contains(got[i], "(cannot be read)") != strings.HasPrefix(want[i], "why") {
			t.Errorf("message %d = %q, want %q", i, got[i], want[i])
		}
	}
}

// An outage that has ended leaves nothing behind: the next failure gets its own five minutes.
func TestQuotedEventFailureAfterAnOutageWaitsAgain(t *testing.T) {
	r := newRig(t)
	r.object("owner", roomA, "chat")
	r.once()
	first := r.say("first")
	r.once()
	r.f.FailNext("/event/", 500, 0)
	r.f.Post(roomA, alice, replyContent(first, "why?"))
	r.once()
	r.clock = r.clock.Add(4 * time.Minute)
	r.f.FailNext("/event/", 500, 0)
	r.once()
	r.once()
	r.clock = r.clock.Add(2 * time.Minute)
	r.f.FailNext("/event/", 500, 0)
	r.f.Post(roomA, alice, replyContent(first, "again?"))
	r.once()
	if got := r.texts(); len(got) != 2 {
		t.Fatalf("posted after one failure: %q", got)
	}
	r.once()
	if got := r.texts(); len(got) != 3 || !strings.Contains(got[1], "> first\n\"why?\"") || !strings.Contains(got[2], "> first\n\"again?\"") {
		t.Errorf("posted %q", got)
	}
}

func TestSlowQuotedEventIsKept(t *testing.T) {
	r := newRig(t)
	r.object("owner", roomA, "chat")
	r.once()
	first := r.say("first")
	r.once()
	r.loop.quoteLimit = time.Nanosecond
	r.f.Post(roomA, alice, replyContent(first, "why?"))
	r.once()
	if got := r.texts(); len(got) != 1 {
		t.Fatalf("posted without the quoted message: %q", got)
	}
	r.loop.quoteLimit = quoteTimeout
	r.once()
	if got := r.texts(); len(got) != 2 || !strings.Contains(got[1], "> first") {
		t.Errorf("posted %q", got)
	}
}

// Each command flag sends its own kind of command as typed, without a template.
func TestEnabledCommandsRunRaw(t *testing.T) {
	const slash, excl = `/compact \@x/y`, `!cat \@x/y`
	for name, tt := range map[string]struct {
		allowed contract.Allowed
		raw     []string // the later message of "/..." and of "!...", empty: through the template
	}{
		"slash on": {contract.Allowed{Slash: true}, []string{slash, ""}},
		"excl on":  {contract.Allowed{Excl: true}, []string{"", excl}},
		"each off": {contract.Allowed{}, []string{"", ""}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.object("owner", roomA, "chat", func(o *contract.Room) {
				o.MentionOnly, o.MentionWords, o.Allowed = true, []string{"robot"}, tt.allowed
			})
			r.once()
			r.say("@robot /compact @x/y")
			r.say("@robot !cat @x/y")
			r.once()
			got := r.posted("chat")
			if len(got) != 2 || !strings.Contains(got[0].Text, `"@robot /compact \\@x/y"`) || !strings.Contains(got[1].Text, `"@robot !cat \\@x/y"`) {
				t.Fatalf("posted %+v", got)
			}
			for i, want := range tt.raw {
				if want == "" {
					want = got[i].Text
				}
				if got[i].FollowupText != want {
					t.Errorf("followup %d = %q, want %q", i, got[i].FollowupText, want)
				}
			}
		})
	}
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
			[]string{"bill.pdf", "application/pdf", "Caption: \"the bill\"", "matrix_attachment with eventId"},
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
