package settingstest

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/szymonrychu/kagent-matrix-connector/internal/settings"
)

// Tables returns the table store on a pool of its own to the database of pool, as the service has
// it: a test that holds connections of pool in transactions cannot starve it. The pool is closed
// when the test ends.
func Tables(t testing.TB, pool *pgxpool.Pool, v settings.Values) *settings.Tables {
	t.Helper()
	cfg := pool.Config()
	cfg.MaxConns = 4
	own, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(own.Close)
	return settings.NewTables(own, v)
}

// Backdate sets the time of the last change of every configuration row (settings, room settings,
// access rules) to at, so that a test can show that a clean-up by age keeps them. A write through
// the store sets that time to now.
func Backdate(t testing.TB, pool *pgxpool.Pool, at time.Time) {
	t.Helper()
	for _, sql := range []string{
		"UPDATE settings SET updated_at = $1",
		"UPDATE room_settings SET updated_at = $1",
		"UPDATE access_rules SET created_at = $1",
	} {
		if _, err := pool.Exec(t.Context(), sql, at); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
}
