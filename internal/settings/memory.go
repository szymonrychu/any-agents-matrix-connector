package settings

import (
	"context"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

// Memory is a Store that keeps the configuration in memory, for tests.
type Memory struct {
	mu       sync.Mutex
	data     Data
	cur      *Snapshot
	nextRule int64
	versions map[string]uint64
}

var _ Store = (*Memory)(nil)

// NewMemory returns an empty Memory with the connector values v.
func NewMemory(v Values) *Memory {
	m := &Memory{data: Data{Connector: Connector{Values: v}, Rooms: map[string]store.RoomSettings{}, AgentRights: map[string]bool{}},
		versions: map[string]uint64{}}
	m.publish()
	return m
}

// publish makes the snapshot of the data; the caller holds the lock.
func (m *Memory) publish() {
	m.data.RoomVersions = map[string]string{}
	for id, n := range m.versions {
		m.data.RoomVersions[id] = strconv.FormatUint(n, 16)
	}
	m.cur = NewSnapshot(m.data)
}

// Update changes the data directly, for what no Writer operation sets: the time limits of a room
// or an agent, the connector values.
func (m *Memory) Update(change func(*Data)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	change(&m.data)
	for _, r := range m.data.Rules {
		m.nextRule = max(m.nextRule, r.ID)
	}
	m.publish()
}

// Current returns the snapshot of the data as it is now.
func (m *Memory) Current(context.Context) (*Snapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cur, nil
}

func opt(o store.Opt[string]) *string {
	if !o.Set || o.Value == "" {
		return nil
	}
	return &o.Value
}

// PatchRoom changes the settings of a room.
func (m *Memory) PatchRoom(_ context.Context, roomID string, p store.RoomSettingsPatch, seen *string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if seen != nil && *seen != m.cur.RoomVersion(roomID) {
		return ErrStale
	}
	r, ok := m.data.Rooms[roomID]
	if !ok {
		r = store.RoomSettings{RoomID: roomID, AgentAliases: []string{}}
	}
	if p.Agent.Set {
		r.Agent = opt(p.Agent)
	}
	if p.Trigger.Set {
		r.Trigger = opt(p.Trigger)
	}
	if p.AgentsMayInitiate.Set {
		r.AgentsMayInitiate = p.AgentsMayInitiate.Value
	}
	if p.AgentsMaySendFiles.Set {
		r.AgentsMaySendFiles = p.AgentsMaySendFiles.Value
	}
	if p.AnonymizeNames.Set {
		r.AnonymizeNames = p.AnonymizeNames.Value
	}
	if p.Paused.Set {
		r.Paused = p.Paused.Value
	}
	if p.AgentAliases.Set {
		r.AgentAliases = slices.Clone(p.AgentAliases.Value)
	}
	r.UpdatedAt = time.Now()
	m.data.Rooms[roomID] = r
	m.versions[roomID]++
	m.publish()
	return nil
}

// AddRule stores a rule.
func (m *Memory) AddRule(_ context.Context, r store.AccessRule) (store.AccessRule, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, have := range m.data.Rules {
		if have.List == r.List && have.Kind == r.Kind && have.Value == r.Value {
			return store.AccessRule{}, ErrRuleExists
		}
	}
	m.nextRule++
	r.ID, r.CreatedAt = m.nextRule, time.Now()
	m.data.Rules = append(m.data.Rules, cloneRule(r))
	m.publish()
	return r, nil
}

// DeleteRule removes a rule.
func (m *Memory) DeleteRule(_ context.Context, id int64) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	i := slices.IndexFunc(m.data.Rules, func(r store.AccessRule) bool { return r.ID == id })
	if i < 0 {
		return false, nil
	}
	m.data.Rules = slices.Delete(m.data.Rules, i, i+1)
	m.publish()
	return true, nil
}

// SetRulePreamble sets the preamble of a rule.
func (m *Memory) SetRulePreamble(_ context.Context, id int64, preamble *string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	i := slices.IndexFunc(m.data.Rules, func(r store.AccessRule) bool { return r.ID == id })
	if i < 0 {
		return false, nil
	}
	m.data.Rules[i].Preamble = cloneStr(preamble)
	m.publish()
	return true, nil
}

// PatchConnector changes the default agent and the preamble.
func (m *Memory) PatchConnector(_ context.Context, p ConnectorPatch) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p.DefaultAgent.Set {
		m.data.Connector.DefaultAgent = p.DefaultAgent.Value
	}
	if p.Preamble.Set {
		m.data.Connector.Preamble = p.Preamble.Value
	}
	m.publish()
	return nil
}

// SetAgentRight allows or forbids an agent to ask for rooms.
func (m *Memory) SetAgentRight(_ context.Context, agent string, may bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data.AgentRights[agent] = may
	m.publish()
	return nil
}
