package store

import (
	"context"
	"time"
)

// GetSyncState returns the only row of sync_state.
func GetSyncState(ctx context.Context, db DB) (SyncState, error) {
	return one[SyncState](ctx, db, "SELECT * FROM sync_state WHERE id = 1")
}

// SetSyncPosition stores the position of the next /sync and the time of the sync that gave it.
// The sync loop calls it in the transaction that stores the events of that sync.
func SetSyncPosition(ctx context.Context, db DB, nextBatch string, at time.Time) error {
	_, err := db.Exec(ctx, "UPDATE sync_state SET next_batch = $1, last_sync_at = $2, updated_at = $2 WHERE id = 1", nextBatch, at)
	return err
}

// SetSyncFilter stores the id of the filter the server made for the sync loop.
func SetSyncFilter(ctx context.Context, db DB, filterID string) error {
	_, err := db.Exec(ctx, "UPDATE sync_state SET filter_id = $1, updated_at = now() WHERE id = 1", filterID)
	return err
}
