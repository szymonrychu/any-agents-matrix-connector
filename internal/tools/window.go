package tools

import (
	"sync"
	"time"
)

const (
	sendsPerMinute = 20
	partsPerHour   = 60
	fetchesPer10   = 10
	repeatWindow   = 60 * time.Second
)

// window holds the times of what counted in a rate limit.
type window []time.Time

// fits forgets what is older than span and says whether n more stay within limit.
func (w *window) fits(now time.Time, span time.Duration, limit, n int) bool {
	for len(*w) > 0 && now.Sub((*w)[0]) >= span {
		*w = (*w)[1:]
	}
	return len(*w)+n <= limit
}

func (w *window) add(now time.Time, n int) {
	for range n {
		*w = append(*w, now)
	}
}

// attempt is a send of the last 60 seconds: a repeat of it takes its transaction ids.
type attempt struct {
	window string
	at     time.Time
}

// roomState is what is kept in memory for one Matrix room.
type roomState struct {
	post sync.Mutex // held while posting, so that the parts of two calls do not mix

	// guarded by post
	sends, parts window
	recent       map[string]attempt

	fetchMu sync.Mutex
	fetches window
}

type roomStates struct {
	mu    sync.Mutex
	rooms map[string]*roomState
}

func (s *roomStates) of(roomID string) *roomState {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rooms == nil {
		s.rooms = map[string]*roomState{}
	}
	if s.rooms[roomID] == nil {
		s.rooms[roomID] = &roomState{recent: map[string]attempt{}}
	}
	return s.rooms[roomID]
}
