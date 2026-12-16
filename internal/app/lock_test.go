package app_test

import (
	"testing"

	"github.com/szymonrychu/kagent-matrix-connector/internal/app"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
)

// The configuration move takes the same lock as the working process, from a package that app does not import.
func TestLockID_IsTheStoreOne(t *testing.T) {
	if app.LockID != store.WorkerLockID {
		t.Errorf("app.LockID = %d, store.WorkerLockID = %d", app.LockID, store.WorkerLockID)
	}
}
