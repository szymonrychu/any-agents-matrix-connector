package store_test

import (
	"testing"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/store/storetest"
)

func TestConfigMigration_OnlyOneRowIsPossible(t *testing.T) {
	db := storetest.New(t)
	exec(t, db, "INSERT INTO config_migration (id, version) VALUES (1, 'v')")
	violates(t, db, checkViolation, "", "INSERT INTO config_migration (id, version) VALUES (2, 'v')")
}
