package store_test

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store/storetest"
)

// createOldTables brings back the four configuration tables of migration 0001 (empty, with the default row of settings).
func createOldTables(t *testing.T, db *pgxpool.Pool) {
	t.Helper()
	exec(t, db, `
		CREATE TABLE access_rules (
			id bigserial PRIMARY KEY, list text NOT NULL, kind text NOT NULL, value text NOT NULL,
			note text NULL, preamble text NULL, created_at timestamptz NOT NULL DEFAULT now());
		CREATE TABLE room_settings (room_id text PRIMARY KEY, paused boolean NOT NULL DEFAULT false);
		CREATE TABLE settings (id smallint PRIMARY KEY, default_agent text NULL, preamble text NULL);
		INSERT INTO settings (id) VALUES (1);
		CREATE TABLE agent_permissions (agent text PRIMARY KEY, may_request_rooms boolean NOT NULL DEFAULT false)`)
}

// oldDatabase is a database as 0.2.0 leaves it, before migration 0006.
func oldDatabase(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	url := storetest.EmptyURL(t)
	if err := store.Migrate(t.Context(), url); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(t.Context(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	exec(t, db, "DELETE FROM goose_db_version WHERE version_id = 6")
	createOldTables(t, db)
	return db, url
}

func tableCount(t *testing.T, db *pgxpool.Pool) int {
	return scalar[int](t, db, "SELECT count(*) FROM pg_tables WHERE schemaname = 'public' AND tablename IN ('access_rules', 'room_settings', 'settings', 'agent_permissions')")
}

func TestDropConfigTables_MovedAndMarkedAreDropped(t *testing.T) {
	db, url := oldDatabase(t)
	exec(t, db, "INSERT INTO access_rules (list, kind, value) VALUES ('deny', 'user', 'a')")
	exec(t, db, "UPDATE settings SET default_agent = 'kagent/chat'")
	exec(t, db, "INSERT INTO config_migration (id, version) VALUES (1, '0.2.0')")
	if err := store.Migrate(t.Context(), url); err != nil {
		t.Fatal(err)
	}
	if n := tableCount(t, db); n != 0 {
		t.Errorf("%d old tables left", n)
	}
	if n := scalar[int](t, db, "SELECT count(*) FROM config_migration"); n != 1 {
		t.Errorf("the mark is gone: %d rows", n)
	}
}

func TestDropConfigTables_UnmovedSettingsAreRefusedAndEverythingStays(t *testing.T) {
	for name, sql := range map[string]string{
		"rule":     "INSERT INTO access_rules (list, kind, value) VALUES ('deny', 'user', 'a')",
		"room":     "INSERT INTO room_settings (room_id) VALUES ('!r:example.com')",
		"right":    "INSERT INTO agent_permissions (agent) VALUES ('kagent/chat')",
		"default":  "UPDATE settings SET default_agent = 'kagent/chat'",
		"preamble": "UPDATE settings SET preamble = 'x'",
	} {
		t.Run(name, func(t *testing.T) {
			db, url := oldDatabase(t)
			exec(t, db, sql)
			err := store.Migrate(t.Context(), url)
			if err == nil || !strings.Contains(err.Error(), "install 0.2.0 first") {
				t.Fatalf("Migrate = %v, want the refusal that names 0.2.0", err)
			}
			if n := tableCount(t, db); n != 4 {
				t.Errorf("%d of 4 old tables left", n)
			}
		})
	}
}

func TestDropConfigTables_FreshInstallWithoutMark(t *testing.T) {
	db := storetest.New(t)
	if n := tableCount(t, db); n != 0 {
		t.Errorf("%d old tables on a fresh install", n)
	}
	if n := scalar[int](t, db, "SELECT count(*) FROM config_migration"); n != 0 {
		t.Errorf("a fresh install has %d marks", n)
	}
}

func TestDropConfigTables_EmptyTablesWithoutMarkAreDropped(t *testing.T) {
	db, url := oldDatabase(t)
	if err := store.Migrate(t.Context(), url); err != nil {
		t.Fatal(err)
	}
	if n := tableCount(t, db); n != 0 {
		t.Errorf("%d old tables left", n)
	}
}
