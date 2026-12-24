// Package contracttest holds fakes of contract.Directory and contract.Status for tests.
package contracttest

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"time"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
)

var (
	_ contract.Directory = (*Directory)(nil)
	_ contract.Status    = (*Status)(nil)
)

type key struct{ namespace, name string }

// Directory is a contract.Directory in memory; the zero value is empty. It is safe for concurrent use.
type Directory struct {
	mu     sync.Mutex
	rooms  map[key]contract.Room
	tokens map[key]string
}

// Put adds or replaces the room.
func (d *Directory) Put(r contract.Room) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.rooms == nil {
		d.rooms = map[key]contract.Room{}
	}
	d.rooms[key{r.Namespace, r.Name}] = r
}

// Delete removes the room.
func (d *Directory) Delete(namespace, name string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.rooms, key{namespace, name})
}

// SetToken sets the token of the pool; an empty one removes it.
func (d *Directory) SetToken(namespace, pool, token string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.tokens == nil {
		d.tokens = map[key]string{}
	}
	d.tokens[key{namespace, pool}] = token
}

func (d *Directory) Room(namespace, name string) (contract.Room, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	r, ok := d.rooms[key{namespace, name}]
	return r, ok
}

func (d *Directory) Rooms(namespace string) []contract.Room {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []contract.Room
	for k, r := range d.rooms {
		if k.namespace == namespace {
			out = append(out, r)
		}
	}
	slices.SortFunc(out, func(a, b contract.Room) int { return cmp.Compare(a.Name, b.Name) })
	return out
}

func (d *Directory) PoolToken(_ context.Context, namespace, pool string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if t := d.tokens[key{namespace, pool}]; t != "" {
		return t, nil
	}
	return "", contract.ErrOperatorNotFound
}

// Status is a contract.Status that remembers the last reasons; the zero value is ready. It is
// safe for concurrent use.
type Status struct {
	mu        sync.Mutex
	rooms     map[key]string
	connected map[key]string
}

func (s *Status) SetRoom(_ context.Context, namespace, name, reason, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rooms == nil {
		s.rooms = map[key]string{}
	}
	s.rooms[key{namespace, name}] = reason
	return nil
}

func (s *Status) SetConnected(_ context.Context, namespace, name, reason, _ string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.connected == nil {
		s.connected = map[key]string{}
	}
	s.connected[key{namespace, name}] = reason
	return nil
}

func (s *Status) RoomEvent(string, string, time.Time) {}

// Reason is the reason of the last SetRoom of the room.
func (s *Status) Reason(namespace, name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rooms[key{namespace, name}]
}

// Connected is the reason of the last SetConnected of the connector.
func (s *Status) Connected(namespace, name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.connected[key{namespace, name}]
}
