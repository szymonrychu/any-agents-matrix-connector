package store_test

import (
	"testing"
	"time"

	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store/storetest"
)

func TestConfigMigration_NoMarkOnANewDatabase(t *testing.T) {
	db := storetest.New(t)
	got, err := store.GetConfigMigration(t.Context(), db)
	if err != nil || got != nil {
		t.Fatalf("GetConfigMigration = %v, %v, want nil, nil", got, err)
	}
}

func TestConfigMigration_SetKeepsOneRowAndTheNewestVersion(t *testing.T) {
	db := storetest.New(t)
	before := time.Now().Add(-time.Minute)
	for _, v := range []string{"0.2.0", "0.2.1"} {
		if err := store.SetConfigMigration(t.Context(), db, v); err != nil {
			t.Fatal(err)
		}
	}
	got, err := store.GetConfigMigration(t.Context(), db)
	if err != nil || got == nil {
		t.Fatalf("GetConfigMigration = %v, %v", got, err)
	}
	if got.Version != "0.2.1" || got.MigratedAt.Before(before) {
		t.Errorf("mark = %+v, want version 0.2.1 and a recent time", got)
	}
	var rows int
	if err := db.QueryRow(t.Context(), "SELECT count(*) FROM config_migration").Scan(&rows); err != nil || rows != 1 {
		t.Errorf("rows = %d, %v, want 1", rows, err)
	}
}

func TestConfigMigration_ClearRemovesTheMark(t *testing.T) {
	db := storetest.New(t)
	if err := store.SetConfigMigration(t.Context(), db, "0.2.0"); err != nil {
		t.Fatal(err)
	}
	if err := store.ClearConfigMigration(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	if got, err := store.GetConfigMigration(t.Context(), db); err != nil || got != nil {
		t.Fatalf("GetConfigMigration = %v, %v, want nil, nil", got, err)
	}
}

func TestConfigMigration_OnlyOneRowIsPossible(t *testing.T) {
	db := storetest.New(t)
	exec(t, db, "INSERT INTO config_migration (id, version) VALUES (1, 'v')")
	violates(t, db, checkViolation, "", "INSERT INTO config_migration (id, version) VALUES (2, 'v')")
}
