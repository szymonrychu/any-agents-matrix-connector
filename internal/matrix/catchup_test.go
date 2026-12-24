package matrix

import (
	"strings"
	"testing"
	"time"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
)

// after is a creation time just behind the last event of the room.
func (r *rig) after(roomID string) func(*contract.Room) {
	events := r.f.Events(roomID)
	at := time.UnixMilli(events[len(events)-1].TS + 1)
	return func(o *contract.Room) { o.Created = at }
}

func TestLostPositionGoesOnAfterTheReceipt(t *testing.T) {
	r := newRig(t)
	r.say("m1")
	r.f.SetReceipt(roomA, r.say("m2"))
	r.say("m3")
	r.say("m4")
	// The object is newer than every message: the receipt alone says where to go on.
	r.object("owner", roomA, "chat", r.after(roomA))
	r.once()
	r.want("chat", "m3,m4")
	r.restart()
	r.once()
	r.want("chat", "m3,m4")
}

func TestLimitedTimelineIsCaughtUp(t *testing.T) {
	r := newRig(t)
	r.say("old1")
	r.say("old2")
	r.object("owner", roomA, "chat", r.after(roomA))
	r.once()
	r.want("chat", "")
	r.f.LimitTimeline(2)
	for _, body := range []string{"1", "2", "3", "4", "5"} {
		r.say(body)
	}
	r.f.EmptyPageNext()
	r.once()
	r.want("chat", "1,2,3,4,5")
}

func TestRoomAddedLaterStartsNow(t *testing.T) {
	r := newRig(t)
	r.once()
	r.say("before")
	r.object("owner", roomA, "chat", r.after(roomA))
	r.once()
	r.want("chat", "")
	r.say("next")
	r.once()
	r.want("chat", "next")
}

func TestHeldRoomIsCaughtUpWhenItsPoolReturns(t *testing.T) {
	tests := map[string]struct{ restart, quiet, refused bool }{
		"same process":                {},
		"after a restart":             {restart: true},
		"pool gone without a message": {quiet: true},
		// Another reference goes too, so the object is not served when the process starts again.
		"another reference missing too": {restart: true, refused: true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.f.AddRoom(roomB, nil, map[string]string{bot: "Bot", alice: "Alice Example"})
			r.pool("other", "other-token")
			r.object("held", roomA, "chat")
			r.object("open", roomB, "other")
			r.once()
			r.say("before")
			r.once()
			r.op.RemovePool(ns, "chat")
			if tt.quiet {
				r.clock = r.clock.Add(poolEvery)
				r.once()
				if got := r.st.Reason(ns, "held"); got != contract.ReasonPoolNotFound {
					t.Fatalf("reason without a message = %q", got)
				}
			}
			r.say("one")
			r.f.Post(roomB, alice, text("there"))
			r.once()
			if got := r.st.Reason(ns, "held"); got != contract.ReasonPoolNotFound {
				t.Fatalf("reason = %q", got)
			}
			if got := r.st.messages["held"]; !strings.Contains(got, `"chat"`) || !strings.Contains(got, `"chat-token"`) {
				t.Errorf("message = %q", got)
			}
			r.want("other", "there")
			r.say("two")
			r.clock = r.clock.Add(saveEvery) // the position moves past the messages
			r.once()
			if tt.refused {
				r.dir.Delete(ns, "held")
			}
			if tt.restart {
				r.restart()
				r.once()
			}
			r.op.AddPool(ns, "chat", "chat-token")
			if tt.refused {
				r.once()
				r.object("held", roomA, "chat")
			}
			r.clock = r.clock.Add(recheck)
			r.once()
			r.want("chat", "before,one,two")
			if got := r.st.Reason(ns, "held"); got != "" {
				t.Errorf("reason = %q", got)
			}
		})
	}
}

// A room that cannot be joined or read stops no other room and loses nothing.
func TestOneFailingRoomStopsNoOtherAndLosesNothing(t *testing.T) {
	tests := map[string]struct {
		path    string
		status  int
		restart bool
	}{
		"history 400":       {path: "/messages", status: 400},
		"history 403":       {path: "/messages", status: 403},
		"history 404":       {path: "/messages", status: 404},
		"history 500":       {path: "/messages", status: 500},
		"join 500":          {path: "/join/", status: 500, restart: true},
		"history, restart":  {path: "/messages", status: 500, restart: true},
		"join 403, restart": {path: "/join/", status: 403, restart: true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.f.AddRoom(roomB, nil, map[string]string{bot: "Bot", alice: "Alice Example"})
			r.pool("other", "other-token")
			r.object("a", roomA, "chat")
			r.object("b", roomB, "other")
			r.once()
			r.say("zero")
			r.once()
			before := r.f.AccountData(position)["next_batch"]

			path := tt.path + roomA
			if tt.path == "/messages" {
				path = roomA + tt.path
			}
			for range 20 {
				r.f.FailNext(path, tt.status, 0)
			}
			r.f.LimitTimeline(1)
			if tt.restart {
				r.restart()
			}
			r.say("one")
			r.say("two")
			r.f.Post(roomB, alice, text("there"))
			r.once()
			r.f.LimitTimeline(50)
			r.say("three")
			r.clock = r.clock.Add(saveEvery)
			r.once()
			r.want("other", "there")
			// A room the bot is not in does not hold the position back.
			if moved := r.f.AccountData(position)["next_batch"] != before; moved && tt.status == 500 && tt.path == "/messages" {
				t.Error("the position moved past a room that is behind")
			}

			r.f.ClearFailures()
			r.clock = r.clock.Add(recheck)
			r.once()
			r.want("chat", "zero,one,two,three")
		})
	}
}

// Another client of the account marks as read; that loses nothing.
func TestForeignReadReceiptLosesNothing(t *testing.T) {
	tests := map[string]bool{"held room": true, "limited timeline": false}
	for name, held := range tests {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.object("owner", roomA, "chat")
			r.once()
			r.say("before")
			r.once()
			if held {
				r.op.RemovePool(ns, "chat")
			} else {
				r.f.LimitTimeline(1)
			}
			r.say("one")
			r.f.SetReceipt(roomA, r.say("two"))
			r.once()
			if held {
				r.op.AddPool(ns, "chat", "chat-token")
				r.clock = r.clock.Add(recheck)
				r.once()
			}
			r.want("chat", "before,one,two")
		})
	}
}

func TestReceiptOnAReactionIsWhereToGoOn(t *testing.T) {
	r := newRig(t)
	id := r.say("old1")
	r.say("old2")
	r.f.SetReceipt(roomA, r.f.PostType(roomA, alice, "m.reaction", map[string]any{
		"m.relates_to": map[string]any{"event_id": id, "key": "x", "rel_type": "m.annotation"}}, 0))
	r.say("new")
	r.object("owner", roomA, "chat", r.after(roomA))
	r.once()
	r.want("chat", "new")
}

// A bridge or a federated server sets its own timestamps.
func TestOldTimestampDoesNotEndTheCatchUp(t *testing.T) {
	r := newRig(t)
	r.object("owner", roomA, "chat", func(o *contract.Room) { o.Created = time.UnixMilli(1000) })
	r.once()
	r.f.LimitTimeline(1)
	r.say("one")
	r.f.PostType(roomA, alice, "m.room.message", text("odd"), 5)
	r.say("two")
	r.once()
	r.want("chat", "one,two")
}

// What was ignored stays ignored: new settings do not bring it back after a restart.
func TestIgnoredMessagesStayIgnoredAfterARestart(t *testing.T) {
	tests := map[string]struct {
		before func(*contract.Room)
		say    func(*rig)
		want   string
	}{
		"allowedSenders widened": {
			before: func(o *contract.Room) { o.AllowedSenders = []string{alice} },
			say: func(r *rig) {
				r.say("first")
				r.f.Post(roomA, "@bob:example.com", text("bob weeks ago"))
			},
			want: "first",
		},
		"trigger from Mention to All, never posted from": {
			before: func(o *contract.Room) { o.MentionOnly = true },
			say: func(r *rig) {
				r.say("chatter 1")
				r.say("chatter 2")
			},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.object("owner", roomA, "chat", tt.before)
			r.once()
			tt.say(r)
			r.once()
			r.clock = r.clock.Add(saveEvery)
			r.once()
			r.object("owner", roomA, "chat")
			r.restart()
			r.once()
			r.want("chat", tt.want)
		})
	}
}
