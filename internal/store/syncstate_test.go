package store_test

import (
	"testing"
	"time"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store/storetest"
)

func TestSyncState_RoundTrip(t *testing.T) {
	ctx, db := t.Context(), storetest.New(t)
	s, err := store.GetSyncState(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if s.NextBatch != nil || s.FilterID != nil || s.LastSyncAt != nil {
		t.Fatalf("fresh state = %+v", s)
	}
	if err := store.SetSyncFilter(ctx, db, "f1"); err != nil {
		t.Fatal(err)
	}
	if err := store.SetSyncPosition(ctx, db, "s1", t0); err != nil {
		t.Fatal(err)
	}
	s, _ = store.GetSyncState(ctx, db)
	if *s.NextBatch != "s1" || *s.FilterID != "f1" || !s.LastSyncAt.Equal(t0) {
		t.Fatalf("state = %+v", s)
	}
	later := t0.Add(24 * time.Hour)
	if err := store.SetSyncPosition(ctx, db, "s2", later); err != nil {
		t.Fatal(err)
	}
	s, _ = store.GetSyncState(ctx, db)
	if *s.NextBatch != "s2" || *s.FilterID != "f1" || !s.LastSyncAt.Equal(later) {
		t.Fatalf("a new position must keep the filter: %+v", s)
	}
}
