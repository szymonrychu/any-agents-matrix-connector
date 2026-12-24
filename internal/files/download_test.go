package files

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
)

func uuidNew() uuid.UUID { return uuid.New() }

// bigAddress makes a download address of a PDF that is too big to come inline.
func bigAddress(t *testing.T, r *rig, cs *mcp.ClientSession, data []byte) string {
	t.Helper()
	out := ok(t, fetch(t, cs, fmt.Sprintf("m%d", r.mediaRow(data, "file", "application/pdf", "d.pdf"))))
	url, _ := out["url"].(string)
	if url == "" {
		t.Fatalf("no address in %v", out)
	}
	return url
}

func smallInline(c *config.Files, _ *settings.Values) { c.InlineMaxBytes = 100 }

func TestDownload_OnceAndExpires(t *testing.T) {
	r := newRig(t, smallInline)
	s := r.session(roomA, false)
	cs := r.agent(s)
	data := pdf(500)
	url := bigAddress(t, r, cs, data)
	resp := r.get(url, s)
	if resp.StatusCode != http.StatusOK || string(readAll(t, resp)) != string(data) {
		t.Fatalf("first GET = %d", resp.StatusCode)
	}
	if cd := resp.Header.Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment") || strings.Contains(cd, "\n") {
		t.Errorf("Content-Disposition = %q", cd)
	}
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" || resp.Header.Get("Cache-Control") != "no-store" {
		t.Errorf("headers = %v", resp.Header)
	}
	if got := r.get(url, s); got.StatusCode != http.StatusNotFound {
		t.Errorf("second GET = %d, want 404", got.StatusCode)
	}
	if n := scalar[int](t, r.db, "SELECT count(*) FROM downloads"); n != 0 {
		t.Errorf("a used download is still stored: %d rows", n)
	}

	url = bigAddress(t, r, cs, pdf(600))
	r.clock.add(10*time.Minute + time.Second)
	if got := r.get(url, s); got.StatusCode != http.StatusNotFound {
		t.Errorf("GET after 10 minutes = %d, want 404", got.StatusCode)
	}
	if n, err := r.f.Sweep(t.Context()); err != nil || n != 1 {
		t.Errorf("sweep = %d %v, want the expired download", n, err)
	}
	if n := scalar[int](t, r.db, "SELECT count(*) FROM downloads"); n != 0 {
		t.Errorf("an expired download is still stored: %d rows", n)
	}
}

func TestDownload_OnlyForItsSession(t *testing.T) {
	r := newRig(t, smallInline)
	a, b := r.session(roomA, false), r.session(roomB, false)
	url := bigAddress(t, r, r.agent(a), pdf(500))
	if resp := r.get(url, b); resp.StatusCode != http.StatusNotFound {
		t.Errorf("GET by another session = %d, want 404", resp.StatusCode)
	}
	if resp := r.do(http.MethodGet, r.local(url), "", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("GET without a caller = %d, want 401", resp.StatusCode)
	}
	if resp := r.get(url, a); resp.StatusCode != http.StatusOK {
		t.Errorf("GET by the owner after a stranger's try = %d, want 200", resp.StatusCode)
	}
}

func TestDownload_StoresOnlyTheHash(t *testing.T) {
	r := newRig(t, smallInline)
	s := r.session(roomA, false)
	url := bigAddress(t, r, r.agent(s), pdf(500))
	token := strings.TrimPrefix(url, public+"/files/")
	if all := scalar[string](t, r.db, "SELECT string_agg(d::text, ' ') FROM downloads d"); strings.Contains(all, token) {
		t.Error("the token is in the downloads table")
	}
	if strings.Contains(r.logs.String(), token) {
		t.Error("the token is in the log")
	}
}

func TestDownload_NoFileBytesInLogs(t *testing.T) {
	r := newRig(t, smallInline)
	s := r.session(roomA, false)
	secret := "CANARY-FILE-CONTENT"
	data := append(pdf(100), []byte(secret)...)
	url := bigAddress(t, r, r.agent(s), data)
	r.get(url, s)
	r.get(url, s)
	if strings.Contains(r.logs.String(), secret) {
		t.Error("file content is in the log")
	}
}
