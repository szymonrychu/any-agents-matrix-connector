package configmove_test

import (
	"testing"

	"github.com/szymonrychu/kagent-matrix-connector/internal/settings/configmove"
)

func tableCounts(t *testing.T, e *env) [3]int {
	t.Helper()
	return [3]int{scalar[int](t, e.pool, "SELECT count(*) FROM access_rules"), scalar[int](t, e.pool, "SELECT count(*) FROM room_settings"),
		scalar[int](t, e.pool, "SELECT count(*) FROM agent_permissions")}
}

func TestWayBack_RefusesWithoutAMarkOrWithoutTheConnectorObject(t *testing.T) {
	e := newEnv(t)
	e.seed()
	before := tableCounts(t, e)
	if err := configmove.ExportToDatabase(t.Context(), e.opts()); err == nil {
		t.Fatal("exported although nothing was moved")
	}
	if tableCounts(t, e) != before {
		t.Error("tables changed")
	}
	e.chart()
	e.mustMigrate(configmove.Mode{})
	// The objects are gone: writing the tables from nothing would delete every rule.
	if err := e.c.Client.Delete(t.Context(), e.getConnector()); err != nil {
		t.Fatal(err)
	}
	if err := configmove.ExportToDatabase(t.Context(), e.opts()); err == nil {
		t.Fatal("exported although the MatrixConnector object is missing")
	}
	if tableCounts(t, e) != before {
		t.Error("tables changed")
	}
	// A repeat after a success finds no mark.
	e.chart()
	if err := configmove.ExportToDatabase(t.Context(), e.opts()); err != nil {
		t.Fatal(err)
	}
	after := tableCounts(t, e)
	if err := configmove.ExportToDatabase(t.Context(), e.opts()); err == nil {
		t.Fatal("second export did not refuse")
	}
	if tableCounts(t, e) != after {
		t.Error("tables changed by the repeat")
	}
}
