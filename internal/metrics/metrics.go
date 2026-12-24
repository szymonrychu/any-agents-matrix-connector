// Package metrics holds the Prometheus metrics of the connector. Every metric without labels is
// registered at 0 when the process starts, so increase() sees its first step.
package metrics

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/anonymize"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/policy"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

// Metrics counts what the parts of the connector report. It fits contract.SyncMetrics,
// contract.TurnMetrics and contract.SendMetrics.
type Metrics struct {
	reg *prometheus.Registry

	lastSync     prometheus.Gauge
	foreignPosts prometheus.Counter
	turns        *prometheus.CounterVec
	turnDuration prometheus.Histogram
	inbound      *prometheus.CounterVec
	sends        *prometheus.CounterVec

	mu       sync.Mutex
	lastSeen time.Time // the newest successful sync, for readiness

	skipped, unclear atomic.Pointer[func() int64]
	configAge        atomic.Pointer[func() float64]
	onTurn           atomic.Pointer[func()]
	db               atomic.Pointer[store.DB]
}

var (
	_ contract.SyncMetrics = (*Metrics)(nil)
	_ contract.TurnMetrics = (*Metrics)(nil)
	_ contract.SendMetrics = (*Metrics)(nil)
)

// New makes the metrics. The ages of the oldest pending post and of the oldest starting run are
// read from the database that WatchAges sets, at each scrape.
func New() *Metrics {
	m := &Metrics{
		reg: prometheus.NewRegistry(),
		lastSync: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "kmc_sync_last_success_timestamp_seconds",
			Help: "Unix time of the last /sync answer that was stored.",
		}),
		foreignPosts: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "kmc_foreign_posts_total",
			Help: "Posts of the bot's account that the connector did not send.",
		}),
		turns: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "kmc_turns_total",
			Help: "Finished turns by result.",
		}, []string{"result"}),
		turnDuration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "kmc_turn_duration_seconds",
			Help:    "Duration of finished turns.",
			Buckets: []float64{5, 15, 30, 60, 120, 300, 600, 1200, 1800, 3600},
		}),
		inbound: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "kmc_inbound_total",
			Help: "Stored messages by status and reason.",
		}, []string{"status", "reason"}),
		sends: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "kmc_sends_total",
			Help: "Posted and failed events by result.",
		}, []string{"result"}),
	}
	m.reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		m.lastSync, m.foreignPosts, m.turns, m.turnDuration, m.inbound, m.sends,
		prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name: "kmc_sync_skipped_total",
			Help: "Events the sync did not store: not readable, or refused by Postgres for their own data.",
		}, func() float64 { return read(&m.skipped) }),
		prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name: "kmc_outbound_unclear_total",
			Help: "Posts that ended failed as unclear because the search for an old post kept failing.",
		}, func() float64 { return read(&m.unclear) }),
	)
	m.reg.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "kmc_config_age_seconds",
		Help: "Seconds since the settings snapshot was last seen to equal the objects in the cluster; grows when the watch is stuck or the API server is away.",
	}, func() float64 {
		if f := m.configAge.Load(); f != nil {
			return (*f)()
		}
		return 0
	}))
	m.reg.MustRegister(&ages{db: &m.db})
	for _, r := range TurnResults {
		m.turns.WithLabelValues(r)
	}
	for _, r := range SendResults {
		m.sends.WithLabelValues(r)
	}
	for _, sr := range InboundSeries() {
		m.inbound.WithLabelValues(sr[0], sr[1])
	}
	return m
}

// The label values that exist at 0 from the start, so that increase() and rate() see the first
// step of each series.
var (
	// TurnResults are the results of a finished turn: done, or the reason of a failed run
	// (internal/turns: the reason constants of open.go, reasonOf in start.go, and the pseudonym
	// refusal of a question).
	TurnResults = []string{
		"done", "timeout", "cancelled", "turn_failed", "rejected", "session_gone", "session_locked",
		"no_reservation", "answer_too_large", "question_not_posted", "question_expired", "unknown_ask",
		"empty_question", "bad_agent", "busy", "not_accepted", "unavailable", anonymize.Refusal,
	}
	// SendResults are the outcomes of a post of the outbox.
	SendResults = []string{"sent", "failed", "refused"}
	// denyRuleKinds are the kinds of a deny rule (policy.ValidateRule, the schema of the access rules).
	denyRuleKinds = []string{"user", "facebook", "room", "alias", "display_name"}
)

// InboundSeries are the status and reason pairs that the sync stores: a new message, and every
// reason of an ignored one (policy decisions, redacted and unsupported events).
func InboundSeries() [][2]string {
	out := [][2]string{{"new", ""}}
	reasons := []string{
		policy.NotAllowed, policy.RoomInfrastructure, policy.RoomEncrypted, policy.ReasonPaused,
		policy.ReasonNotMentioned, policy.ReasonQueueFull, policy.ReasonError,
		store.ReasonRedacted, store.ReasonUnsupportedContent,
	}
	for _, k := range denyRuleKinds {
		reasons = append(reasons, policy.Denied(k))
	}
	for _, r := range reasons {
		out = append(out, [2]string{"ignored", r})
	}
	return out
}

func read(p *atomic.Pointer[func() int64]) float64 {
	if f := p.Load(); f != nil {
		return float64((*f)())
	}
	return 0
}

// WatchAges makes the age gauges read db; until then they are left out.
func (m *Metrics) WatchAges(db store.DB) { m.db.Store(&db) }

// WatchSkipped makes kmc_sync_skipped_total read f (Syncer.Skipped).
func (m *Metrics) WatchSkipped(f func() int64) { m.skipped.Store(&f) }

// WatchUnclear makes kmc_outbound_unclear_total read f (Outbox.Unclear).
func (m *Metrics) WatchUnclear(f func() int64) { m.unclear.Store(&f) }

// WatchConfigAge makes kmc_config_age_seconds read f.
func (m *Metrics) WatchConfigAge(f func() float64) { m.configAge.Store(&f) }

// OnTurn sets the function that is called after each finished turn; it must not block.
func (m *Metrics) OnTurn(f func()) { m.onTurn.Store(&f) }

// Synced records a stored /sync answer.
func (m *Metrics) Synced(at time.Time) {
	m.lastSync.Set(float64(at.UnixNano()) / 1e9)
	m.mu.Lock()
	if at.After(m.lastSeen) {
		m.lastSeen = at
	}
	m.mu.Unlock()
}

// LastSync returns the time of the newest stored /sync answer, zero before the first.
func (m *Metrics) LastSync() time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastSeen
}

// ForeignPost counts a post of the bot's account that the connector did not send.
func (m *Metrics) ForeignPost() { m.foreignPosts.Inc() }

// Inbound counts a stored message.
func (m *Metrics) Inbound(status, reason string) { m.inbound.WithLabelValues(status, reason).Inc() }

// Turn counts a finished turn.
func (m *Metrics) Turn(result string, d time.Duration) {
	m.turns.WithLabelValues(result).Inc()
	m.turnDuration.Observe(d.Seconds())
	if f := m.onTurn.Load(); f != nil {
		(*f)()
	}
}

// Sent counts a posted or failed event.
func (m *Metrics) Sent(result string) { m.sends.WithLabelValues(result).Inc() }

// Handler serves the metrics in the Prometheus text format.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{})
}

// ages reads the age of the oldest pending post and of the oldest starting run at each scrape.
// When the database cannot answer, both are left out of that scrape.
type ages struct{ db *atomic.Pointer[store.DB] }

var (
	outboundAge = prometheus.NewDesc("kmc_outbound_oldest_pending_seconds",
		"Age of the oldest post that waits to be sent, 0 when none waits.", nil, nil)
	startingAge = prometheus.NewDesc("kmc_run_oldest_starting_seconds",
		"Age of the oldest turn that waits for kagent to take it, 0 when none waits.", nil, nil)
)

func (a *ages) Describe(ch chan<- *prometheus.Desc) {
	ch <- outboundAge
	ch <- startingAge
}

func (a *ages) Collect(ch chan<- prometheus.Metric) {
	db := a.db.Load()
	if db == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var outbound, starting float64
	err := (*db).QueryRow(ctx, `
		SELECT COALESCE(EXTRACT(EPOCH FROM now() - (SELECT min(created_at) FROM outbound WHERE status = 'pending')), 0)::float8,
		       COALESCE(EXTRACT(EPOCH FROM now() - (SELECT min(started_at) FROM runs WHERE status = 'starting')), 0)::float8`).
		Scan(&outbound, &starting)
	if err != nil {
		slog.Warn("metrics: ages not read", slog.String("error_kind", "database"))
		return
	}
	ch <- prometheus.MustNewConstMetric(outboundAge, prometheus.GaugeValue, outbound)
	ch <- prometheus.MustNewConstMetric(startingAge, prometheus.GaugeValue, starting)
}
