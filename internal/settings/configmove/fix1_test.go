package configmove_test

import (
	"testing"
	"time"

	"github.com/szymonrychu/kagent-matrix-connector/internal/settings/configmove"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
)

// Another pod finishes the move while this one waits for the lock: this one must not plan from the old tables.
func TestMigrate_TheMarkIsReadAgainAfterTheLock(t *testing.T) {
	e := newEnv(t)
	s := e.seed()
	e.chart()
	release := holdLock(t, e)
	go func() {
		time.Sleep(300 * time.Millisecond)
		e.sql("DELETE FROM access_rules WHERE id = $1", s.denyUser.ID)
		if err := store.SetConfigMigration(t.Context(), e.pool, "other-pod"); err != nil {
			t.Error(err)
		}
		release()
	}()
	e.mustMigrate(configmove.Mode{})
	if rules, rooms := e.count(); rules+rooms != 0 {
		t.Errorf("%d rules and %d rooms written after the mark was set meanwhile", rules, rooms)
	}
}
