package metrics_test

import (
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/metrics"
)

var _ contract.Metrics = (*metrics.Metrics)(nil)

func TestMetrics_Counts(t *testing.T) {
	m := metrics.New()
	m.Synced("messenger", time.Unix(1_800_000_000, 0))
	m.Inbound("messenger", "posted")
	m.Sent("matrix_send", "sent")
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	body, _ := io.ReadAll(rec.Body)
	for _, want := range []string{
		`amc_sync_last_success_timestamp_seconds{connector="messenger"} 1.8e+09`,
		`amc_inbound_total{connector="messenger",result="posted"} 1`,
		`amc_sends_total{result="sent",tool="matrix_send"} 1`,
		"go_goroutines",
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("no %s", want)
		}
	}
}
