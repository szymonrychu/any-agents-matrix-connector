package turns

import (
	"strings"
	"testing"
	"time"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/kagent/fakekagent"
)

// The wakes are enough: with a clock that stands still a message starts its turn, an answer is
// taken, and what came during a turn starts the next one at its end.
func TestWakes_NothingWaitsForTheClock(t *testing.T) {
	const settle = 50 * time.Millisecond // until the engine has seen the last change and sleeps
	r := newRig(t)
	r.noTime = true
	release := make(chan struct{})
	r.srv.OnTurn(func(turn fakekagent.Turn) {
		if strings.Contains(turn.Text, ">one<") {
			<-release
		}
		if strings.Contains(turn.Text, ">two<") {
			_, _ = turn.Ask(contract.Question{Text: "Sure?"})
		}
	})
	r.start()
	r.message(roomA, "one")
	r.untilStatus(roomA, "running")
	r.message(roomA, "two")
	time.Sleep(settle)
	close(release)
	r.until("the question", func() bool { return len(r.posts("question")) == 1 })
	r.postAll()
	time.Sleep(settle)
	r.message(roomA, "yes")
	r.untilStates(roomA, "one: handled", "two: handled", "yes: handled")
	select {
	case <-r.outbox:
	default:
		t.Error("the outbox was not woken for the question")
	}
}
