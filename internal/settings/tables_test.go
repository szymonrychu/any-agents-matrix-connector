package settings_test

import (
	"context"
	"testing"
	"time"

	"github.com/szymonrychu/kagent-matrix-connector/internal/settings"
	"github.com/szymonrychu/kagent-matrix-connector/internal/settings/settingstest"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store/storetest"
)

func TestTables_Conformance(t *testing.T) {
	settingstest.Run(t, func(t *testing.T, v settings.Values) settings.Store {
		return settingstest.Tables(t, storetest.New(t), v)
	})
}

func TestTables_LimitsComeFromTheValuesNotFromTheDatabase(t *testing.T) {
	pool := storetest.New(t)
	v := settings.DefaultValues()
	v.Limits.Turns.MaxNewSessions = 9
	s := settingstest.Tables(t, pool, v)
	snap, err := s.Current(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if snap.Limits().Turns.MaxNewSessions != 9 {
		t.Errorf("limit = %d", snap.Limits().Turns.MaxNewSessions)
	}
	// Per-room and per-agent time limits have no table: they are empty.
	if got := snap.RunTimeout("!r:example.com", "ns/a"); got != v.Limits.Turns.RunTimeout {
		t.Errorf("RunTimeout = %s, want the connector's %s", got, v.Limits.Turns.RunTimeout)
	}
}

func TestTables_TwoProcessesSeeEachOthersWrites(t *testing.T) {
	pool := storetest.New(t)
	a := settingstest.Tables(t, pool, settings.DefaultValues())
	b := settingstest.Tables(t, pool, settings.DefaultValues())
	if err := a.PatchRoom(t.Context(), "!r:example.com", store.RoomSettingsPatch{Paused: store.Put(true)}, nil); err != nil {
		t.Fatal(err)
	}
	snap, err := b.Current(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !snap.Room("!r:example.com").Paused {
		t.Error("a write of one process was not seen by the other at once: the pause of a room must count at once")
	}
}

// A snapshot is read on a pool of its own: a caller that holds every connection of the main pool
// in transactions can still take one, and a writer too.
func TestTables_ReadsAndWritesNeedNoConnectionOfTheCallersPool(t *testing.T) {
	url := storetest.EmptyURL(t)
	if err := store.Migrate(t.Context(), url); err != nil {
		t.Fatal(err)
	}
	main, err := store.Open(t.Context(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(main.Close)
	tables, err := settings.OpenTables(t.Context(), url, settings.DefaultValues())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tables.Close)

	var held []interface{ Rollback(context.Context) error }
	for range int(main.Config().MaxConns) {
		tx, err := main.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, tx)
	}
	t.Cleanup(func() {
		for _, tx := range held {
			_ = tx.Rollback(context.WithoutCancel(t.Context()))
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := tables.PatchRoom(ctx, "!r:example.com", store.RoomSettingsPatch{Paused: store.Put(true)}, nil); err != nil {
		t.Fatalf("write with the main pool exhausted: %v", err)
	}
	snap, err := tables.Current(ctx)
	if err != nil {
		t.Fatalf("read with the main pool exhausted: %v", err)
	}
	if !snap.Room("!r:example.com").Paused {
		t.Error("the write is not in the snapshot")
	}
}
