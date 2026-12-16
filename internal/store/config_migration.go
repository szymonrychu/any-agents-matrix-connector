package store

import (
	"context"
	"time"
)

// ConfigMigration is the row of config_migration: the mark that the configuration was moved into
// the cluster objects.
type ConfigMigration struct {
	ID         int16
	MigratedAt time.Time
	Version    string
}

// GetConfigMigration returns the mark, nil when the configuration was not moved.
func GetConfigMigration(ctx context.Context, db DB) (*ConfigMigration, error) {
	return maybe[ConfigMigration](ctx, db, "SELECT * FROM config_migration WHERE id = 1")
}

// SetConfigMigration sets the mark, or sets its time and version again when it is there.
func SetConfigMigration(ctx context.Context, db DB, version string) error {
	_, err := db.Exec(ctx, `
		INSERT INTO config_migration (id, version) VALUES (1, $1)
		ON CONFLICT (id) DO UPDATE SET migrated_at = now(), version = EXCLUDED.version`, version)
	return err
}

// ClearConfigMigration removes the mark.
func ClearConfigMigration(ctx context.Context, db DB) error {
	_, err := db.Exec(ctx, "DELETE FROM config_migration")
	return err
}
