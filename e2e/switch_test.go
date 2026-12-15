package e2e

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/szymonrychu/kagent-matrix-connector/internal/kagent/fakekagent"
	"github.com/szymonrychu/kagent-matrix-connector/internal/matrix/fakesynapse"
)

// lab stands in for the old connector with its rules for one room: it answers each message of a
// person once, as the bot's account, unless a deny rule for the room is set. A message it saw
// while denied is refused for good: lab never picks it up later.
type lab struct {
	hs   *fakesynapse.Server
	room string

	mu       sync.Mutex
	denied   bool
	seen     map[string]bool
	accepted string // the last message lab took
	n        int
	done     chan struct{}
	stopped  chan struct{}
}

func startLab(t *testing.T, hs *fakesynapse.Server, room string) *lab {
	l := &lab{hs: hs, room: room, seen: map[string]bool{}, done: make(chan struct{}), stopped: make(chan struct{})}
	go l.loop()
	t.Cleanup(func() { close(l.done); <-l.stopped })
	return l
}

func (l *lab) loop() {
	defer close(l.stopped)
	for {
		select {
		case <-l.done:
			return
		case <-time.After(50 * time.Millisecond):
		}
		l.mu.Lock()
		for _, e := range l.hs.Events(l.room) {
			if e.Type != "m.room.message" || e.Sender == l.hs.UserID || e.StateKey != nil || l.seen[e.EventID] {
				continue
			}
			l.seen[e.EventID] = true
			if l.denied {
				continue
			}
			l.n++
			l.hs.PostWithTxn(l.room, l.hs.UserID, fmt.Sprintf("lab-%d", l.n), map[string]any{
				"msgtype": "m.text", "body": "lab answer",
				"m.relates_to": map[string]any{"m.in_reply_to": map[string]any{"event_id": e.EventID}},
			})
			l.accepted = e.EventID
		}
		l.mu.Unlock()
	}
}

// deny adds or removes lab's deny rule for the room.
func (l *lab) deny(on bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.denied = on
}

// last is the last message lab accepted, after every message so far was looked at.
func (l *lab) last(t *testing.T) string {
	t.Helper()
	waitFor(t, "lab to look at every message", func() bool {
		l.mu.Lock()
		defer l.mu.Unlock()
		for _, e := range l.hs.Events(l.room) {
			if e.Type == "m.room.message" && e.Sender != l.hs.UserID && !l.seen[e.EventID] {
				return false
			}
		}
		return true
	})
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.accepted
}

// TestSwitchDrill follows plan.md "Switching your DM" with one fake homeserver, the new binary
// and lab: messages before, during and after the switch each get one answer, and so do they
// around the rollback; what nobody answered is printed by room pause and sent again.
func TestSwitchDrill(t *testing.T) {
	r := newRig(t)
	r.dm(roomA, alice, "Alice")
	hold := make(chan struct{})
	r.fk.OnTurn(func(tn fakekagent.Turn) {
		if strings.Contains(tn.Text, "rollback one") {
			select {
			case <-hold:
			case <-tn.Stopped():
			}
		}
		answerEach(tn)
	})
	labs := startLab(t, r.hs, roomA)

	// 1. The new connector runs, knows the room, stores its messages and does not answer there.
	r.waitReady(r.serve(nil))
	r.waitRoom(roomA)
	before := r.hs.Post(roomA, alice, text("before the switch"))
	r.waitStored(before)
	waitFor(t, "lab's answer", func() bool { return r.repliesTo(roomA, before) == 1 })

	// 2 to 5. Lab is silenced by its deny rule; the last message it accepted is the marker.
	labs.deny(true)
	marker := labs.last(t)
	if marker != before {
		t.Fatalf("lab's last message = %s, want %s", marker, before)
	}
	during := []string{r.hs.Post(roomA, alice, text("during one")), r.hs.Post(roomA, alice, text("during two"))}
	for _, e := range during {
		r.waitStored(e)
	}
	labs.last(t)
	notes := `{"settings": {"trigger": null, "agent_aliases": ["assistant"], "anonymize_names": false, "agents_may_initiate": true, "agents_may_send_files": true},
		"notes": [{"section": "preferences", "body": "plain text", "version": 3}]}`
	if _, errOut, code := r.run(notes, "room", "import", "--room", roomA, "--agent", agent.String()); code != 0 {
		t.Fatalf("room import = %d: %s", code, errOut)
	}

	// 6. Allow the room in the new connector after the marker: the gap is answered now.
	out, errOut, code := r.run("", "room", "take-over", "--room", roomA, "--after-event", marker)
	if code != 0 || !strings.Contains(out, "2 messages will be answered") {
		t.Fatalf("room take-over = %d: %s %s", code, out, errOut)
	}
	after := r.hs.Post(roomA, alice, text("after the switch"))
	for _, e := range append(during, after) {
		waitFor(t, "the answer of the new connector", func() bool { return r.repliesTo(roomA, e) == 1 && r.settled() })
	}

	// Rollback: pause the room while a turn runs; it waits for that turn and prints what
	// nobody answered.
	first := r.hs.Post(roomA, alice, text("rollback one"))
	r.waitStored(first)
	waitFor(t, "the held turn", func() bool {
		return scalar[int](t, r.pool, "SELECT count(*) FROM runs WHERE status IN ('running', 'waiting')") == 1
	})
	second := r.hs.Post(roomA, alice, text("rollback two"))
	r.waitStored(second)
	type result struct {
		out, err string
		code     int
	}
	paused := make(chan result, 1)
	go func() {
		o, e, c := r.run("", "room", "pause", "--room", roomA, "--wait", "--show-text")
		paused <- result{o, e, c}
	}()
	waitFor(t, "the pause", func() bool {
		return scalar[bool](t, r.pool, "SELECT COALESCE((SELECT paused FROM room_settings WHERE room_id = $1), false)", roomA)
	})
	close(hold)
	var res result
	select {
	case res = <-paused:
	case <-time.After(wait):
		t.Fatal("room pause --wait did not return")
	}
	if res.code != 0 || !strings.Contains(res.out, second) || !strings.Contains(res.out, "rollback two") || strings.Contains(res.out, first) {
		t.Fatalf("room pause = %d:\n%s\n%s", res.code, res.out, res.err)
	}
	exported, errOut, code := r.run("", "room", "export", "--room", roomA)
	var got, want any
	_ = json.Unmarshal([]byte(exported), &got)
	_ = json.Unmarshal([]byte(notes), &want)
	if code != 0 || !sameJSON(got, want) {
		t.Errorf("room export = %d %s: %s, want %s", code, errOut, exported, notes)
	}

	labs.deny(false)
	again := r.hs.Post(roomA, alice, text("rollback two")) // sent again by its writer
	later := r.hs.Post(roomA, alice, text("after the rollback"))
	for _, e := range []string{again, later} {
		waitFor(t, "lab's answer after the rollback", func() bool { return r.repliesTo(roomA, e) == 1 })
	}
	waitFor(t, "the new connector to store both", func() bool {
		r.waitStored(later)
		return r.settled()
	})
	time.Sleep(2 * time.Second) // a wrong second answer would come now

	for name, e := range map[string]string{"before": before, "during one": during[0], "during two": during[1], "after": after,
		"rollback one": first, "rollback two again": again, "after the rollback": later} {
		if n := r.repliesTo(roomA, e); n != 1 {
			t.Errorf("%s has %d answers, want 1", name, n)
		}
	}
	if n := r.repliesTo(roomA, second); n != 0 {
		t.Errorf("the paused message has %d answers, want 0 (it is printed and sent again)", n)
	}
	if st := scalar[string](t, r.pool, "SELECT status || ':' || reason FROM inbound WHERE event_id = $1", later); st != "ignored:paused" {
		t.Errorf("new connector stored the message after the rollback as %s", st)
	}
}

// Parity M4 "crawled again for each moved room": every room taken over gets its own crawl of the
// history from before the connector knew it, once its first turn binds a session there.
func TestE2E_MovedRoomIsCrawled(t *testing.T) {
	r := newRig(t)
	people := map[string]string{roomA: alice, roomB: bob}
	old := map[string][]string{}
	for room, person := range people {
		r.dm(room, person, "Person")
		for n := range 3 {
			old[room] = append(old[room], r.hs.Post(room, person, text(fmt.Sprintf("old %s %d", room, n))))
		}
	}
	r.fk.OnTurn(answerEach)
	r.waitReady(r.serve(nil))
	for room, person := range people {
		r.waitRoom(room)
		marker := r.hs.Post(room, person, text("last one of the old connector"))
		r.waitStored(marker)
		gap := r.hs.Post(room, person, text("first one for the new connector"))
		r.waitStored(gap)
		if out, errOut, code := r.run("", "room", "take-over", "--room", room, "--after-event", marker); code != 0 {
			t.Fatalf("take-over %s = %d: %s %s", room, code, out, errOut)
		}
		waitFor(t, "the answer in "+room, func() bool { return r.repliesTo(room, gap) == 1 })
	}
	for room := range people {
		waitFor(t, "the crawl of "+room, func() bool {
			return scalar[int](t, r.pool, "SELECT count(*) FROM history_crawls WHERE room_id = $1 AND status = 'done'", room) == 1
		})
		for _, e := range old[room] {
			if n := scalar[int](t, r.pool, "SELECT count(*) FROM inbound WHERE event_id = $1 AND room_id = $2 AND source = 'history'", e, room); n != 1 {
				t.Errorf("old message %s of %s: %d history rows, want 1", e, room, n)
			}
		}
	}
	if n := scalar[int](t, r.pool, "SELECT count(*) FROM history_crawls"); n != 2 {
		t.Errorf("%d crawls, want one per moved room", n)
	}
}
