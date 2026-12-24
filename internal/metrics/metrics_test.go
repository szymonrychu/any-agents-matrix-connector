package metrics_test

import (
	"io"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/metrics"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store/storetest"
)

var (
	_ contract.SyncMetrics = (*metrics.Metrics)(nil)
	_ contract.TurnMetrics = (*metrics.Metrics)(nil)
	_ contract.SendMetrics = (*metrics.Metrics)(nil)
)

func scrape(t *testing.T, m *metrics.Metrics) string {
	t.Helper()
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	b, _ := io.ReadAll(rec.Body)
	return string(b)
}

func value(t *testing.T, text, series string) float64 {
	t.Helper()
	m := regexp.MustCompile("(?m)^" + regexp.QuoteMeta(series) + " (\\S+)$").FindStringSubmatch(text)
	if m == nil {
		t.Fatalf("no series %s in:\n%s", series, text)
	}
	v, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// The counters exist at 0 from the start, so an alert on their rise works from the first scrape.
func TestMetrics_ZeroAtStart(t *testing.T) {
	m := metrics.New()
	text := scrape(t, m)
	for _, s := range []string{"kmc_foreign_posts_total", "kmc_sync_skipped_total", "kmc_outbound_unclear_total", "kmc_sync_last_success_timestamp_seconds"} {
		if v := value(t, text, s); v != 0 {
			t.Errorf("%s = %v, want 0", s, v)
		}
	}
	// Every known label value is there at 0 too.
	var labelled []string
	for _, r := range metrics.TurnResults {
		labelled = append(labelled, `kmc_turns_total{result="`+r+`"}`)
	}
	for _, r := range metrics.SendResults {
		labelled = append(labelled, `kmc_sends_total{result="`+r+`"}`)
	}
	for _, sr := range metrics.InboundSeries() {
		labelled = append(labelled, `kmc_inbound_total{reason="`+sr[1]+`",status="`+sr[0]+`"}`)
	}
	for _, s := range labelled {
		if v := value(t, text, s); v != 0 {
			t.Errorf("%s = %v, want 0", s, v)
		}
	}
	for _, want := range []string{`kmc_turns_total{result="done"}`, `kmc_turns_total{result="timeout"}`, `kmc_sends_total{result="failed"}`,
		`kmc_inbound_total{reason="",status="new"}`, `kmc_inbound_total{reason="denied: user",status="ignored"}`,
		`kmc_inbound_total{reason="queue_full",status="ignored"}`, `kmc_inbound_total{reason="unsupported_content",status="ignored"}`} {
		if !slices.Contains(labelled, want) {
			t.Errorf("%s is not created at the start", want)
		}
	}
	if !strings.Contains(text, "go_goroutines") || !strings.Contains(text, "process_") {
		t.Error("Go or process collector missing")
	}
	if strings.Contains(text, "kmc_outbound_oldest_pending_seconds") {
		t.Error("age gauges without a database")
	}
}

func TestMetrics_Counts(t *testing.T) {
	m := metrics.New()
	skipped, unclear := int64(3), int64(2)
	m.WatchSkipped(func() int64 { return skipped })
	m.WatchUnclear(func() int64 { return unclear })
	at := time.Unix(1_800_000_000, 0)
	m.Synced(at)
	m.ForeignPost()
	m.Turn("done", 40*time.Second)
	m.Turn("done", 10*time.Second)
	m.Turn("failed", time.Second)
	m.Inbound("ignored", "not_allowed")
	m.Sent("sent")
	text := scrape(t, m)
	for s, want := range map[string]float64{
		"kmc_sync_skipped_total":                                   3,
		"kmc_outbound_unclear_total":                               2,
		"kmc_sync_last_success_timestamp_seconds":                  1.8e9,
		"kmc_foreign_posts_total":                                  1,
		`kmc_turns_total{result="done"}`:                           2,
		`kmc_turns_total{result="failed"}`:                         1,
		"kmc_turn_duration_seconds_count":                          3,
		`kmc_inbound_total{reason="not_allowed",status="ignored"}`: 1,
		`kmc_sends_total{result="sent"}`:                           1,
	} {
		if v := value(t, text, s); v != want {
			t.Errorf("%s = %v, want %v", s, v, want)
		}
	}
	if !m.LastSync().Equal(at) {
		t.Errorf("LastSync = %v", m.LastSync())
	}
}

// The ages come from the database at each scrape: the oldest pending post and the oldest run that
// is still starting; 0 without one.
func TestMetrics_Ages(t *testing.T) {
	db := storetest.New(t)
	m := metrics.New()
	m.WatchAges(db)
	text := scrape(t, m)
	for _, s := range []string{"kmc_outbound_oldest_pending_seconds", "kmc_run_oldest_starting_seconds"} {
		if v := value(t, text, s); v != 0 {
			t.Errorf("%s = %v with no rows, want 0", s, v)
		}
	}
	if _, err := db.Exec(t.Context(), `INSERT INTO outbound (room_id, kind, body, txn_id, status, created_at)
		VALUES ('!r:example.com', 'agent', 'x', 't1', 'pending', now() - interval '90 seconds')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(t.Context(), `INSERT INTO runs (room_id, agent, kind, status, started_at)
		VALUES ('!r:example.com', 'kagent/chat', 'first', 'starting', now() - interval '30 seconds')`); err != nil {
		t.Fatal(err)
	}
	text = scrape(t, m)
	if v := value(t, text, "kmc_outbound_oldest_pending_seconds"); v < 89 || v > 200 {
		t.Errorf("outbound age = %v, want about 90", v)
	}
	if v := value(t, text, "kmc_run_oldest_starting_seconds"); v < 29 || v > 200 {
		t.Errorf("run age = %v, want about 30", v)
	}
}
