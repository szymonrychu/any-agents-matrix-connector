package store

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
)

// ErrRuleExists is the error of AddRule for a rule that is stored already.
var ErrRuleExists = errors.New("the access rule exists already")

// Opt is a field of a patch: it changes the stored value when Set is true and keeps it
// otherwise. Setting a text to "" clears it, and setting a list to nil or empty empties it.
type Opt[T any] struct {
	Set   bool
	Value T
}

// Put returns an Opt that changes the field to v.
func Put[T any](v T) Opt[T] { return Opt[T]{Set: true, Value: v} }

// Rules returns all access rules, the lowest id first. The caller validates nothing here: a
// kind that policy does not know never matches.
func Rules(ctx context.Context, db DB) ([]AccessRule, error) {
	rows, err := db.Query(ctx, "SELECT * FROM access_rules ORDER BY id")
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByName[AccessRule])
}

// AddRule stores the list, kind, value, note and preamble of r, which policy.ValidateRule has
// checked, and returns the row. ErrRuleExists says the same rule is stored. A rule the database
// refuses (an allow rule for a display name) is an error.
func AddRule(ctx context.Context, db DB, r AccessRule) (AccessRule, error) {
	rows, err := db.Query(ctx, `
		INSERT INTO access_rules (list, kind, value, note, preamble) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (list, kind, value) DO NOTHING RETURNING *`, r.List, r.Kind, r.Value, r.Note, r.Preamble)
	if err != nil {
		return AccessRule{}, err
	}
	added, err := pgx.CollectRows(rows, pgx.RowToStructByName[AccessRule])
	if err != nil {
		return AccessRule{}, err
	}
	if len(added) == 0 {
		return AccessRule{}, ErrRuleExists
	}
	return added[0], nil
}

// DeleteRule removes a rule and says whether there was one.
func DeleteRule(ctx context.Context, db DB, id int64) (bool, error) {
	tag, err := db.Exec(ctx, "DELETE FROM access_rules WHERE id = $1", id)
	return tag.RowsAffected() == 1, err
}

// SetRulePreamble sets the text that goes to the agent for senders of the rule, nil removes it.
// It says whether the rule exists.
func SetRulePreamble(ctx context.Context, db DB, id int64, preamble *string) (bool, error) {
	tag, err := db.Exec(ctx, "UPDATE access_rules SET preamble = $2 WHERE id = $1", id, preamble)
	return tag.RowsAffected() == 1, err
}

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

// RoomSettingsFor returns the settings of the room; without a row they are the defaults.
func RoomSettingsFor(ctx context.Context, db DB, roomID string) (RoomSettings, error) {
	rs, err := maybe[RoomSettings](ctx, db, "SELECT * FROM room_settings WHERE room_id = $1", roomID)
	if err != nil {
		return RoomSettings{}, err
	}
	if rs == nil {
		return RoomSettings{RoomID: roomID, AgentAliases: []string{}}, nil
	}
	return *rs, nil
}

// RoomSettingsRow is a row of room_settings with its version.
type RoomSettingsRow struct {
	RoomSettings
	Version string
}

// AllRoomSettings returns the settings of every room that has a row, with the version of each row:
// a text that changes with every write of the row.
func AllRoomSettings(ctx context.Context, db DB) ([]RoomSettingsRow, error) {
	rows, err := db.Query(ctx, "SELECT rs.*, md5(rs::text) AS version FROM room_settings rs ORDER BY room_id")
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByName[RoomSettingsRow])
}

// RoomSettingsVersion returns the version of the settings row of a room, "0" when it has none.
func RoomSettingsVersion(ctx context.Context, db DB, roomID string) (string, error) {
	var v string
	err := db.QueryRow(ctx, "SELECT md5(rs::text) FROM room_settings rs WHERE room_id = $1", roomID).Scan(&v)
	if errors.Is(err, pgx.ErrNoRows) {
		return "0", nil
	}
	return v, err
}

// LockRoomSettings waits for the lock of the settings of a room and holds it until the
// transaction ends. It is not the lock of LockRoom: whoever holds that one may write settings.
func LockRoomSettings(ctx context.Context, tx pgx.Tx, roomID string) error {
	return lockKey(ctx, tx, "room-settings:"+roomID)
}

func nullable(o Opt[string]) *string {
	if !o.Set || o.Value == "" {
		return nil
	}
	return &o.Value
}

func flag(o Opt[bool]) *bool {
	if !o.Set {
		return nil
	}
	return &o.Value
}

// SetRoomSettings applies the patch in one statement and returns the row as it is afterwards.
func SetRoomSettings(ctx context.Context, db DB, roomID string, p RoomSettingsPatch) (RoomSettings, error) {
	aliases := p.AgentAliases.Value
	if aliases == nil {
		aliases = []string{}
	}
	return one[RoomSettings](ctx, db, `
		INSERT INTO room_settings AS rs (room_id, agent, trigger, agents_may_initiate, agents_may_send_files,
			anonymize_names, paused, agent_aliases)
		VALUES ($1, $2, $3, COALESCE($4, false), COALESCE($5, false), COALESCE($6, false), COALESCE($7, false),
			CASE WHEN $8 THEN $9::text[] ELSE '{}' END)
		ON CONFLICT (room_id) DO UPDATE SET
			agent = CASE WHEN $10 THEN EXCLUDED.agent ELSE rs.agent END,
			trigger = CASE WHEN $11 THEN EXCLUDED.trigger ELSE rs.trigger END,
			agents_may_initiate = COALESCE($4, rs.agents_may_initiate),
			agents_may_send_files = COALESCE($5, rs.agents_may_send_files),
			anonymize_names = COALESCE($6, rs.anonymize_names),
			paused = COALESCE($7, rs.paused),
			agent_aliases = CASE WHEN $8 THEN EXCLUDED.agent_aliases ELSE rs.agent_aliases END,
			updated_at = now()
		RETURNING *`,
		roomID, nullable(p.Agent), nullable(p.Trigger),
		flag(p.AgentsMayInitiate), flag(p.AgentsMaySendFiles), flag(p.AnonymizeNames), flag(p.Paused),
		p.AgentAliases.Set, aliases, p.Agent.Set, p.Trigger.Set)
}

// SettingsPatch changes the only row of settings; a field that is not set keeps its value.
type SettingsPatch struct {
	DefaultAgent Opt[string] // namespace/name
	Preamble     Opt[string]
}

// GetSettings returns the settings of the connector.
func GetSettings(ctx context.Context, db DB) (Settings, error) {
	return one[Settings](ctx, db, "SELECT * FROM settings WHERE id = 1")
}

// SetSettings applies the patch and returns the row as it is afterwards.
func SetSettings(ctx context.Context, db DB, p SettingsPatch) (Settings, error) {
	return one[Settings](ctx, db, `
		UPDATE settings SET
			default_agent = CASE WHEN $3 THEN $1 ELSE default_agent END,
			preamble = CASE WHEN $4 THEN $2 ELSE preamble END,
			updated_at = now()
		WHERE id = 1 RETURNING *`, nullable(p.DefaultAgent), nullable(p.Preamble), p.DefaultAgent.Set, p.Preamble.Set)
}

// AgentPermission tells whether the agent (namespace/name) may ask for rooms. Without a row it
// may not.
func AgentPermission(ctx context.Context, db DB, agent string) (bool, error) {
	p, err := maybe[AgentPermissions](ctx, db, "SELECT * FROM agent_permissions WHERE agent = $1", agent)
	return p != nil && p.MayRequestRooms, err
}

// AllAgentPermissions returns the right of every agent that has a row.
func AllAgentPermissions(ctx context.Context, db DB) (map[string]bool, error) {
	rows, err := db.Query(ctx, "SELECT agent, may_request_rooms FROM agent_permissions")
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	var agent string
	var may bool
	_, err = pgx.ForEachRow(rows, []any{&agent, &may}, func() error { out[agent] = may; return nil })
	return out, err
}

// SetAgentPermission allows or forbids the agent to ask for rooms.
func SetAgentPermission(ctx context.Context, db DB, agent string, mayRequestRooms bool) error {
	_, err := db.Exec(ctx, `
		INSERT INTO agent_permissions (agent, may_request_rooms) VALUES ($1, $2)
		ON CONFLICT (agent) DO UPDATE SET may_request_rooms = EXCLUDED.may_request_rooms`, agent, mayRequestRooms)
	return err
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
