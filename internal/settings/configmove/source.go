package configmove

import (
	"context"

	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
)

// source is what the old tables hold.
type source struct {
	settings store.Settings
	rooms    []store.RoomSettings
	rules    []store.AccessRule
	rights   map[string]bool
}

func readSource(ctx context.Context, db store.DB) (source, error) {
	var s source
	var err error
	if s.settings, err = store.GetSettings(ctx, db); err != nil {
		return s, err
	}
	rows, err := store.AllRoomSettings(ctx, db)
	if err != nil {
		return s, err
	}
	for _, r := range rows {
		s.rooms = append(s.rooms, r.RoomSettings)
	}
	if s.rules, err = store.Rules(ctx, db); err != nil {
		return s, err
	}
	s.rights, err = store.AllAgentPermissions(ctx, db)
	return s, err
}

// numbers are the rows of access_rule_ids; empty while the schema does not have the table.
type numbers struct {
	byUID map[string]int64
	byID  map[int64]string
}

func readNumbers(ctx context.Context, db store.DB) (numbers, error) {
	n := numbers{byUID: map[string]int64{}, byID: map[int64]string{}}
	var has bool
	if err := db.QueryRow(ctx, "SELECT to_regclass('access_rule_ids') IS NOT NULL").Scan(&has); err != nil || !has {
		return n, err
	}
	rows, err := db.Query(ctx, "SELECT id, object_uid FROM access_rule_ids")
	if err != nil {
		return n, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var uid string
		if err := rows.Scan(&id, &uid); err != nil {
			return n, err
		}
		n.byUID[uid], n.byID[id] = id, uid
	}
	return n, rows.Err()
}

// readMark returns the mark; nil while the schema does not have the table or the move was not done.
func readMark(ctx context.Context, db store.DB) (*store.ConfigMigration, error) {
	var has bool
	if err := db.QueryRow(ctx, "SELECT to_regclass('config_migration') IS NOT NULL").Scan(&has); err != nil || !has {
		return nil, err
	}
	return store.GetConfigMigration(ctx, db)
}
