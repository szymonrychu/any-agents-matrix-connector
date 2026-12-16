package configmove_test

import (
	"errors"
	"testing"

	"github.com/szymonrychu/kagent-matrix-connector/internal/settings/configmove"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
)

func TestCheckMoved(t *testing.T) {
	e := newEnv(t)
	check := func() error { return configmove.CheckMoved(t.Context(), e.url) }
	if err := check(); err != nil {
		t.Fatalf("empty tables: %v", err)
	}
	e.room("!r:example.com", store.RoomSettingsPatch{Paused: store.Put(true)})
	if err := check(); !errors.Is(err, configmove.ErrNotMoved) {
		t.Fatalf("a room in the tables and no mark: err = %v", err)
	}
	if err := store.SetConfigMigration(t.Context(), e.pool, "v"); err != nil {
		t.Fatal(err)
	}
	if err := check(); err != nil {
		t.Fatalf("mark set: %v", err)
	}
	e.sql("DROP TABLE access_rules, room_settings, agent_permissions")
	if err := check(); err != nil {
		t.Fatalf("mark set and the tables gone: %v", err)
	}
	e.sql("DELETE FROM config_migration")
	if err := check(); err != nil {
		t.Fatalf("no mark and the tables gone: %v", err)
	}
}

func TestCheckMoved_EachTableCounts(t *testing.T) {
	for name, sql := range map[string]string{
		"rule":     "INSERT INTO access_rules (list, kind, value) VALUES ('deny', 'user', 'a')",
		"right":    "INSERT INTO agent_permissions (agent, may_request_rooms) VALUES ('kagent/chat', false)",
		"default":  "UPDATE settings SET default_agent = 'kagent/chat'",
		"preamble": "UPDATE settings SET preamble = 'x'",
	} {
		e := newEnv(t)
		e.sql(sql)
		if err := configmove.CheckMoved(t.Context(), e.url); !errors.Is(err, configmove.ErrNotMoved) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}
