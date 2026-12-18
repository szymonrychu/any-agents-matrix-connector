package store

import "strings"

// Opt is a field of a patch: it changes the stored value when Set is true and keeps it
// otherwise. Setting a text to "" clears it, and setting a list to nil or empty empties it.
type Opt[T any] struct {
	Set   bool
	Value T
}

// Put returns an Opt that changes the field to v.
func Put[T any](v T) Opt[T] { return Opt[T]{Set: true, Value: v} }

// RoomSettingsPatch changes the settings of a room; a field that is not set keeps its value, and
// a room without a row starts with the defaults: no agent of its own, the group trigger of the
// settings, every flag off, no aliases. A save that does not name a flag never changes it, because
// the flags grant rights (and Paused is the way to stop a room at once).
type RoomSettingsPatch struct {
	Agent              Opt[string] // namespace/name, "" means the default agent
	Trigger            Opt[string] // all or mention, "" means the default of the settings
	AgentsMayInitiate  Opt[bool]
	AgentsMaySendFiles Opt[bool]
	AnonymizeNames     Opt[bool]
	Paused             Opt[bool]
	AgentAliases       Opt[[]string]
}

// EffectiveAgent is the agent that answers in the room: its own, else the default of the
// settings. It is not ok when neither is set or the name is not namespace/name, so the room
// stays silent.
func EffectiveAgent(rs RoomSettings, s Settings) (agent string, ok bool) {
	for _, candidate := range []*string{rs.Agent, s.DefaultAgent} {
		if candidate == nil || *candidate == "" {
			continue
		}
		namespace, name, found := strings.Cut(*candidate, "/")
		if found && namespace != "" && name != "" && !strings.Contains(name, "/") {
			return *candidate, true
		}
		return "", false
	}
	return "", false
}
