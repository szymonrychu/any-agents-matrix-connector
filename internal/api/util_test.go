package api

import (
	"encoding/json"
	"net/url"
	"os"
	"testing"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
)

func urlEscape(s string) string { return url.PathEscape(s) }

func writeFile(path, text string) error { return os.WriteFile(path, []byte(text), 0o600) }

func decodeInto(b []byte, v any) error { return json.Unmarshal(b, v) }

func mustSnap(t *testing.T, w *world) *settings.Snapshot {
	t.Helper()
	s, err := w.sets.Current(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return s
}
