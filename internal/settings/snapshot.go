package settings

import (
	"crypto/md5" //nolint:gosec // a fingerprint, not a secret
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

// Data is what a Snapshot is made of. NewSnapshot copies it, so a Data that is changed afterwards
// does not change the Snapshot.
type Data struct {
	Connector Connector
	// Rooms holds the settings of the rooms that have an entry, by room id.
	Rooms map[string]store.RoomSettings
	// RoomVersions says the version of each room's entry; a room without one gets a version
	// that is made from its entry.
	RoomVersions map[string]string
	// Rules are all access rules; the snapshot keeps them in the order of their numbers.
	Rules []store.AccessRule
	// AgentRights says per agent (namespace/name) whether it may ask for rooms.
	AgentRights map[string]bool
	// RoomRunTimeouts and AgentRunTimeouts are the time limits of a turn set for one room or one
	// agent; a missing or zero entry means none is set.
	RoomRunTimeouts  map[string]time.Duration
	AgentRunTimeouts map[string]time.Duration
}

// Snapshot is the configuration at one moment. It never changes, and everything it returns is a
// copy, so a caller may change it freely.
type Snapshot struct {
	data Data
}

// NewSnapshot makes a Snapshot of d.
func NewSnapshot(d Data) *Snapshot {
	c := Data{
		Connector:        d.Connector,
		Rooms:            make(map[string]store.RoomSettings, len(d.Rooms)),
		RoomVersions:     maps.Clone(d.RoomVersions),
		Rules:            make([]store.AccessRule, len(d.Rules)),
		AgentRights:      maps.Clone(d.AgentRights),
		RoomRunTimeouts:  maps.Clone(d.RoomRunTimeouts),
		AgentRunTimeouts: maps.Clone(d.AgentRunTimeouts),
	}
	for id, r := range d.Rooms {
		c.Rooms[id] = cloneRoom(r)
	}
	for i, r := range d.Rules {
		c.Rules[i] = cloneRule(r)
	}
	// A rule without a number yet (0) comes after all numbered ones, in the order it came in.
	slices.SortStableFunc(c.Rules, func(a, b store.AccessRule) int {
		if (a.ID == 0) != (b.ID == 0) {
			return cmpInt64(boolInt64(a.ID == 0), boolInt64(b.ID == 0))
		}
		return cmpInt64(a.ID, b.ID)
	})
	if c.RoomVersions == nil {
		c.RoomVersions = map[string]string{}
	}
	for id, r := range c.Rooms {
		if _, ok := c.RoomVersions[id]; !ok {
			sum := md5.Sum(fmt.Appendf(nil, "%+v", r)) //nolint:gosec // see the import
			c.RoomVersions[id] = hex.EncodeToString(sum[:])
		}
	}
	return &Snapshot{data: c}
}

func boolInt64(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

func cmpInt64(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func cloneStr(s *string) *string {
	if s == nil {
		return nil
	}
	c := *s
	return &c
}

func cloneRoom(r store.RoomSettings) store.RoomSettings {
	r.Agent, r.Trigger = cloneStr(r.Agent), cloneStr(r.Trigger)
	r.AgentAliases = slices.Clone(r.AgentAliases)
	if r.AgentAliases == nil {
		r.AgentAliases = []string{}
	}
	return r
}

func cloneRule(r store.AccessRule) store.AccessRule {
	r.Note, r.Preamble = cloneStr(r.Note), cloneStr(r.Preamble)
	return r
}

// Connector returns the settings of the connector as a whole.
func (s *Snapshot) Connector() Connector { return s.data.Connector }

// Limits returns the limits of the connector.
func (s *Snapshot) Limits() Limits { return s.data.Connector.Limits }

// WithLimits returns a Snapshot like this one with the limits that change makes. The command that
// answers a gap of messages whole, past the queue limit, uses it.
func (s *Snapshot) WithLimits(change func(*Limits)) *Snapshot {
	d := s.data
	change(&d.Connector.Limits)
	return NewSnapshot(d)
}

// Room returns the settings of a room: the defaults for a room without an entry (no agent of its
// own, the group trigger, every flag off, no aliases).
func (s *Snapshot) Room(roomID string) store.RoomSettings {
	if r, ok := s.data.Rooms[roomID]; ok {
		return cloneRoom(r)
	}
	return store.RoomSettings{RoomID: roomID, AgentAliases: []string{}}
}

// RoomVersion is the version of the settings of a room, opaque: the form that shows the settings
// carries it back, and a patch with another version than the current one is stale. A room without
// an entry has the version "0".
func (s *Snapshot) RoomVersion(roomID string) string {
	if v, ok := s.data.RoomVersions[roomID]; ok {
		return v
	}
	return "0"
}

// EffectiveAgent is the agent that answers in the room: its own, else the default of the
// connector. It is not ok when neither is set or the name is not namespace/name, so the room
// stays silent.
func (s *Snapshot) EffectiveAgent(roomID string) (agent string, ok bool) {
	return s.EffectiveAgentWith(roomID, "")
}

// EffectiveAgentWith is EffectiveAgent as it would be once the room's own agent were set to
// agent; an empty agent leaves the room's as it is.
func (s *Snapshot) EffectiveAgentWith(roomID, agent string) (string, bool) {
	rs := s.Room(roomID)
	if agent != "" {
		rs.Agent = &agent
	}
	var def *string
	if d := s.data.Connector.DefaultAgent; d != "" {
		def = &d
	}
	return store.EffectiveAgent(rs, store.Settings{DefaultAgent: def})
}

// TriggerInput gives what policy.EffectiveTrigger needs besides the kind and size of the room:
// the room's own trigger (nil when it has none) and the trigger of the connector for groups.
func (s *Snapshot) TriggerInput(roomID string) (room *string, group string) {
	return s.Room(roomID).Trigger, s.data.Connector.GroupTrigger
}

// Rules returns the access rules in the order of their numbers.
func (s *Snapshot) Rules() []store.AccessRule {
	out := make([]store.AccessRule, len(s.data.Rules))
	for i, r := range s.data.Rules {
		out[i] = cloneRule(r)
	}
	return out
}

// AgentMayRequestRooms tells whether the agent (namespace/name) may ask for rooms. An agent
// without an entry may not.
func (s *Snapshot) AgentMayRequestRooms(agent string) bool { return s.data.AgentRights[agent] }

// AgentRights returns the right of every agent that has an entry, also those that may not.
func (s *Snapshot) AgentRights() map[string]bool {
	out := maps.Clone(s.data.AgentRights)
	if out == nil {
		out = map[string]bool{}
	}
	return out
}

// RunTimeout is the longest a turn of the agent in the room may take: the room's own limit,
// else the agent's, else the connector's.
func (s *Snapshot) RunTimeout(roomID, agent string) time.Duration {
	if d := s.data.RoomRunTimeouts[roomID]; d > 0 {
		return d
	}
	if d := s.data.AgentRunTimeouts[agent]; d > 0 {
		return d
	}
	return s.data.Connector.Limits.Turns.RunTimeout
}

// RunTimeoutSource says where RunTimeout comes from: "room", "agent", "connector", or "builtin" when
// the connector's value is the built-in one.
func (s *Snapshot) RunTimeoutSource(roomID, agent string) string {
	switch {
	case s.data.RoomRunTimeouts[roomID] > 0:
		return "room"
	case s.data.AgentRunTimeouts[agent] > 0:
		return "agent"
	case s.data.Connector.Limits.Turns.RunTimeout != DefaultLimits().Turns.RunTimeout:
		return "connector"
	}
	return "builtin"
}
