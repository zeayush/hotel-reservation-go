package lock

import "github.com/prometheus/client_golang/prometheus"

// Metrics are the lock's counters. A nil *Metrics records nothing, for tests
// that don't care.
type Metrics struct {
	acquired      prometheus.Counter
	contended     prometheus.Counter
	lost          prometheus.Counter
	backendErrors prometheus.Counter
}

// NewMetrics registers the lock's counters with reg.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		acquired: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "lock_acquired_total",
			Help: "Leases acquired.",
		}),
		contended: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "lock_contention_total",
			Help: "Acquire attempts that found a key already held.",
		}),
		lost: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "lock_lost_total",
			Help: "Leases found expired or taken over while in use; counted once per lease (A3).",
		}),
		backendErrors: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "lock_backend_errors_total",
			Help: "Redis errors seen by the locker (they feed the breaker).",
		}),
	}
	reg.MustRegister(m.acquired, m.contended, m.lost, m.backendErrors)
	return m
}

func (m *Metrics) incAcquired() {
	if m != nil {
		m.acquired.Inc()
	}
}

func (m *Metrics) incContended() {
	if m != nil {
		m.contended.Inc()
	}
}

func (m *Metrics) incLost() {
	if m != nil {
		m.lost.Inc()
	}
}

func (m *Metrics) incBackendError() {
	if m != nil {
		m.backendErrors.Inc()
	}
}
