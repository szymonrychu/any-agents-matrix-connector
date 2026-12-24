package fakekagent

import (
	"sort"
	"sync"
	"time"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/kagent"
)

// Clock is a clock that only moves when a test calls Advance. It fits kagent.Clock and
// Server.SetClock.
type Clock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*timer
}

// NewClock returns a clock that stands at start.
func NewClock(start time.Time) *Clock { return &Clock{now: start} }

// Now returns the time of the clock.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// NewTimer returns a timer that fires when the clock has moved d.
func (c *Clock) NewTimer(d time.Duration) kagent.Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &timer{c: c, at: c.now.Add(d), ch: make(chan time.Time, 1)}
	c.timers = append(c.timers, t)
	return t
}

// Advance moves the clock by d and fires the timers that are due, oldest first.
func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	var due []*timer
	rest := c.timers[:0]
	for _, t := range c.timers {
		if t.at.After(c.now) {
			rest = append(rest, t)
		} else {
			due = append(due, t)
		}
	}
	c.timers = rest
	now := c.now
	c.mu.Unlock()
	sort.Slice(due, func(i, j int) bool { return due[i].at.Before(due[j].at) })
	for _, t := range due {
		t.ch <- now
	}
}

// Timers returns how many timers wait.
func (c *Clock) Timers() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.timers)
}

// BlockUntil waits until at least n timers wait, so that a test advances the clock only after the
// goroutines under test have started to wait. It gives up after 10 s of real time. Any timer
// counts, also the time limit of a request in flight: when the test must move the clock for one
// particular wait, use BlockUntilTimer, or the wait may not have started yet.
func (c *Clock) BlockUntil(n int) {
	c.poll("timers never reached the expected count", func() bool { return c.Timers() >= n })
}

// BlockUntilTimer waits until a timer waits that is due in exactly d from the time of the clock.
// A test that is about to Advance(d) for one particular wait calls it for that wait, so that a
// timer of another goroutine, such as the time limit of a request, cannot stand in for it. It gives
// up after 10 s of real time.
func (c *Clock) BlockUntilTimer(d time.Duration) {
	c.poll("no timer is due in "+d.String(), func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, t := range c.timers {
			if t.at.Sub(c.now) == d {
				return true
			}
		}
		return false
	})
}

func (c *Clock) poll(why string, ok func() bool) {
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			panic("fakekagent: clock: " + why)
		}
		time.Sleep(time.Millisecond)
	}
}

type timer struct {
	c  *Clock
	at time.Time
	ch chan time.Time
}

func (t *timer) C() <-chan time.Time { return t.ch }

func (t *timer) Stop() bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	for i, o := range t.c.timers {
		if o == t {
			t.c.timers = append(t.c.timers[:i], t.c.timers[i+1:]...)
			return true
		}
	}
	return false
}
