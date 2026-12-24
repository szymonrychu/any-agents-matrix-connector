package settings_test

import (
	"testing"
	"time"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings/settingstest"
)

func TestMemory_Conformance(t *testing.T) {
	settingstest.Run(t, func(_ *testing.T, v settings.Values) settings.Store { return settings.NewMemory(v) })
}

func TestMemory_UpdateChangesWhatTheWriterCannot(t *testing.T) {
	m := settings.NewMemory(settings.DefaultValues())
	m.Update(func(d *settings.Data) {
		d.AgentRunTimeouts = map[string]time.Duration{"ns/a": time.Hour}
	})
	snap, err := m.Current(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if got := snap.RunTimeout("!x:example.com", "ns/a"); got != time.Hour {
		t.Errorf("RunTimeout = %s", got)
	}
}
