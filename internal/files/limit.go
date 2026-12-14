package files

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

// A file is held whole in memory while it is read, converted and written, so the process handles
// only maxInFlight of them at once, whatever the number of sessions. A request waits for a slot at
// most slotWait (and never longer than its own context), then it is refused as busy.
const (
	maxInFlight = 8
	retryAfter  = "5"
)

var (
	slotWait = 10 * time.Second
	slots    = make(chan struct{}, maxInFlight)

	errBusy = errors.New("files: busy")

	// transferTimeout is how long one transfer may take from the moment it holds its slot. A
	// slow client cannot keep a slot longer.
	transferTimeout = 60 * time.Second

	deadlineWarned sync.Once
)

// setDeadline puts a deadline on a transfer with set (SetReadDeadline or SetWriteDeadline of the
// response controller). A writer that cannot is logged once and the transfer goes on without.
// The returned function clears the deadline again: the server does not, and a kept-alive
// connection would otherwise fail on its next request.
func (f *Files) setDeadline(set func(time.Time) error) (clear func()) {
	clear = func() { _ = set(time.Time{}) }
	if err := set(time.Now().Add(transferTimeout)); err != nil {
		deadlineWarned.Do(func() {
			f.log.Warn("transfers have no time limit: the connection does not support deadlines", slog.String("error_type", fmt.Sprintf("%T", err)))
		})
	}
	return clear
}

// slot is a place of the limit.
type slot struct {
	from chan struct{} // the limit it was taken from
	once sync.Once
	kept atomic.Bool
}

func (s *slot) free() { s.once.Do(func() { <-s.from }) }

// Release gives the slot back, unless KeepUntil took it over.
func (s *slot) Release() {
	if !s.kept.Load() {
		s.free()
	}
}

// KeepUntil keeps the slot after Release, until wait returns: work that went on after its
// request gave up still holds its file.
func (s *slot) KeepUntil(wait func()) {
	s.kept.Store(true)
	go func() { wait(); s.free() }()
}

// acquire takes a slot, or fails with errBusy after slotWait.
func acquire(ctx context.Context) (*slot, error) {
	ctx, cancel := context.WithTimeout(ctx, slotWait)
	defer cancel()
	from := slots
	select {
	case from <- struct{}{}:
		return &slot{from: from}, nil
	case <-ctx.Done():
		return nil, errBusy
	}
}
