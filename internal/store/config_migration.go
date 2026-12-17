package store

import "time"

// ConfigMigration is the row of config_migration: the mark that the configuration was moved into
// the cluster objects (set by 0.2.0). Migration 0006 reads it in SQL; no Go code does.
type ConfigMigration struct {
	ID         int16
	MigratedAt time.Time
	Version    string
}
