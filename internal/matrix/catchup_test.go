package matrix

import (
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
	for name, restart := range map[string]bool{"same process": false, "after a restart": true} {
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
			r.say("one")
			r.f.Post(roomB, alice, text("there"))
			r.once()
			if got := r.st.Reason(ns, "held"); got != contract.ReasonPoolNotFound {
				t.Fatalf("reason = %q", got)
			}
			r.want("other", "there")
			r.say("two")
			r.clock = r.clock.Add(saveEvery) // the position moves past the messages
			r.once()
			if restart {
				r.object("held", roomA, "chat", func(o *contract.Room) { o.Held = true })
				r.restart()
				r.once()
			}
			r.op.AddPool(ns, "chat", "chat-token")
			r.clock = r.clock.Add(recheck)
			r.once()
			r.want("chat", "before,one,two")
			if got := r.st.Reason(ns, "held"); got != "" {
				t.Errorf("reason = %q", got)
			}
		})
	}
}

func TestHoldSurvivesAFailedJoin(t *testing.T) {
	r := newRig(t)
	r.object("owner", roomA, "chat")
	r.once()
	r.op.RemovePool(ns, "chat")
	r.say("waiting")
	r.clock = r.clock.Add(saveEvery) // the position moves past the message
	r.once()
	r.op.AddPool(ns, "chat", "chat-token")
	r.object("owner", roomA, "chat", func(o *contract.Room) { o.Held = true })
	r.restart()
	r.f.FailNext("/join/", 500, 0)
	if err := r.loop.once(t.Context()); err == nil {
		t.Fatal("the failed join is not an error")
	}
	r.once()
	r.want("chat", "waiting")
}
