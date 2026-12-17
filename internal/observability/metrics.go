package observability

import (
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Metrics holds the bridge's Prometheus collectors. No label carries a
// credential or any client-controlled value.
type Metrics struct {
	sessions    prometheus.Gauge
	messages    *prometheus.CounterVec
	messageSize prometheus.Histogram
	requests    *prometheus.CounterVec
	requestDur  prometheus.Histogram
}

// NewMetrics creates the collectors and registers them with reg.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		sessions: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "smtp_bridge_sessions_active",
			Help: "Open SMTP sessions.",
		}),
		messages: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "smtp_bridge_messages_total",
			Help: "Messages by result (sent, tempfail, permfail, aborted).",
		}, []string{"result"}),
		messageSize: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "smtp_bridge_message_size_bytes",
			Help:    "Size of received messages in bytes.",
			Buckets: prometheus.ExponentialBuckets(1024, 4, 9), // 1 KiB .. 64 MiB
		}),
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "smtp_bridge_backend_requests_total",
			Help: "Backend API requests by backend and HTTP status (\"error\" when there was no response).",
		}, []string{"backend", "status"}),
		requestDur: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "smtp_bridge_backend_request_duration_seconds",
			Help:    "Backend API request duration in seconds.",
			Buckets: prometheus.DefBuckets,
		}),
	}
	reg.MustRegister(m.sessions, m.messages, m.messageSize, m.requests, m.requestDur)
	return m
}

// SessionOpened counts a new SMTP session.
func (m *Metrics) SessionOpened() { m.sessions.Inc() }

// SessionClosed counts the end of an SMTP session.
func (m *Metrics) SessionClosed() { m.sessions.Dec() }

// Message records a finished transaction.
func (m *Metrics) Message(result string, sizeBytes int64) {
	m.messages.WithLabelValues(result).Inc()
	m.messageSize.Observe(float64(sizeBytes))
}

// BackendRequest records one backend API call. A status of 0 (no response)
// is labelled "error".
func (m *Metrics) BackendRequest(backend string, status int, d time.Duration) {
	s := "error"
	if status != 0 {
		s = strconv.Itoa(status)
	}
	m.requests.WithLabelValues(backend, s).Inc()
	m.requestDur.Observe(d.Seconds())
}
