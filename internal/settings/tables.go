package settings

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
)

// tablePoolConns is the size of the pool that Tables opens for itself.
const tablePoolConns = 4

// Tables is the Store on the tables of the database, plus the values from the environment. It has
// no per-room and no per-agent time limit: the tables have no field for it.
//
// It reads and writes on a pool of its own (OpenTables), never on the pool of the callers. A
// caller that holds a connection in a transaction and then asks for a snapshot or writes settings
// would otherwise wait for a second connection of the same pool, and with every connection held
// that way nobody is ever served. Here a call holds one connection for its own statements only
// and waits for nothing else while it does, so the pool is always served.
type Tables struct {
	p      *pgxpool.Pool
	owned  bool
	values Values
}

var _ Store = (*Tables)(nil)

// OpenTables opens the pool of its own for the tables at url.
func OpenTables(ctx context.Context, url string, v Values) (*Tables, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("settings: %w", err)
	}
	cfg.MaxConns = tablePoolConns
	p, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("settings: %w", err)
	}
	if err := p.Ping(ctx); err != nil {
		p.Close()
		return nil, fmt.Errorf("settings: %w", err)
	}
	return &Tables{p: p, owned: true, values: v}, nil
}

// NewTables uses the pool p, which the caller keeps (Close does not close it). It must not be a
// pool that the callers hold connections of while they use this Tables: see Tables.
func NewTables(p *pgxpool.Pool, v Values) *Tables { return &Tables{p: p, values: v} }

// Close closes the pool that OpenTables opened.
func (t *Tables) Close() {
	if t.owned {
		t.p.Close()
	}
}

// Current reads all tables in one transaction, so that the snapshot is one moment of the database.
func (t *Tables) Current(ctx context.Context) (*Snapshot, error) {
	d := Data{Connector: Connector{Values: t.values}, Rooms: map[string]store.RoomSettings{}}
	err := pgx.BeginTxFunc(ctx, t.p, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		s, err := store.GetSettings(ctx, tx)
		if err != nil {
			return err
		}
		if s.DefaultAgent != nil {
			d.Connector.DefaultAgent = *s.DefaultAgent
		}
		if s.Preamble != nil {
			d.Connector.Preamble = *s.Preamble
		}
		rooms, err := store.AllRoomSettings(ctx, tx)
		if err != nil {
			return err
		}
		d.RoomVersions = make(map[string]string, len(rooms))
		for _, r := range rooms {
			d.Rooms[r.RoomID], d.RoomVersions[r.RoomID] = r.RoomSettings, r.Version
		}
		if d.Rules, err = store.Rules(ctx, tx); err != nil {
			return err
		}
		d.AgentRights, err = store.AllAgentPermissions(ctx, tx)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("settings: read: %w", err)
	}
	return NewSnapshot(d), nil
}

// PatchRoom changes the settings of a room; the check of the version and the write are one
// transaction under a lock of the room's settings.
func (t *Tables) PatchRoom(ctx context.Context, roomID string, patch store.RoomSettingsPatch, seen *string) error {
	return store.InTx(ctx, t.p, func(tx pgx.Tx) error {
		if err := store.LockRoomSettings(ctx, tx, roomID); err != nil {
			return err
		}
		if seen != nil {
			v, err := store.RoomSettingsVersion(ctx, tx, roomID)
			if err != nil {
				return err
			}
			if v != *seen {
				return ErrStale
			}
		}
		_, err := store.SetRoomSettings(ctx, tx, roomID, patch)
		return err
	})
}

// AddRule stores a rule.
func (t *Tables) AddRule(ctx context.Context, r store.AccessRule) (store.AccessRule, error) {
	added, err := store.AddRule(ctx, t.p, r)
	if errors.Is(err, store.ErrRuleExists) {
		return store.AccessRule{}, ErrRuleExists
	}
	return added, err
}

// DeleteRule removes a rule.
func (t *Tables) DeleteRule(ctx context.Context, id int64) (bool, error) {
	return store.DeleteRule(ctx, t.p, id)
}

// SetRulePreamble sets the preamble of a rule.
func (t *Tables) SetRulePreamble(ctx context.Context, id int64, preamble *string) (bool, error) {
	return store.SetRulePreamble(ctx, t.p, id, preamble)
}

// PatchConnector changes the default agent and the preamble.
func (t *Tables) PatchConnector(ctx context.Context, p ConnectorPatch) error {
	_, err := store.SetSettings(ctx, t.p, store.SettingsPatch{DefaultAgent: p.DefaultAgent, Preamble: p.Preamble})
	return err
}

// SetAgentRight allows or forbids an agent to ask for rooms.
func (t *Tables) SetAgentRight(ctx context.Context, agent string, may bool) error {
	return store.SetAgentPermission(ctx, t.p, agent, may)
}
