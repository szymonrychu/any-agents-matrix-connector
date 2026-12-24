// Package metrics holds the Prometheus metrics of the connector.
package metrics

import (
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
)

var _ contract.Metrics = (*Metrics)(nil)

// Metrics counts what the parts of the connector report.
type Metrics struct {
	reg      *prometheus.Registry
	lastSync *prometheus.GaugeVec
	inbound  *prometheus.CounterVec
	sends    *prometheus.CounterVec
}

// New makes the metrics.
func New() *Metrics {
	m := &Metrics{
		reg: prometheus.NewRegistry(),
		lastSync: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "amc_sync_last_success_timestamp_seconds",
			Help: "Unix time of the last /sync answer that was handled.",
		}, []string{"connector"}),
		inbound: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "amc_inbound_total",
			Help: "Incoming messages by result.",
		}, []string{"connector", "result"}),
		sends: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "amc_sends_total",
			Help: "Calls of the tools that post, by result.",
		}, []string{"tool", "result"}),
	}
	m.reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		m.lastSync, m.inbound, m.sends,
	)
	return m
}

// Synced records a handled /sync answer.
func (m *Metrics) Synced(connector string, at time.Time) {
	m.lastSync.WithLabelValues(connector).Set(float64(at.UnixNano()) / 1e9)
}

// Forget drops the time of the last sync of a connector that is gone, so it does not look stuck.
func (m *Metrics) Forget(connector string) { m.lastSync.DeleteLabelValues(connector) }

// Inbound counts an incoming message.
func (m *Metrics) Inbound(connector, result string) {
	m.inbound.WithLabelValues(connector, result).Inc()
}

// Sent counts a post of a tool.
func (m *Metrics) Sent(tool, result string) { m.sends.WithLabelValues(tool, result).Inc() }

// Handler serves the metrics in the Prometheus text format.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{})
}
