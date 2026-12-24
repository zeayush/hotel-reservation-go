package booking

import "github.com/prometheus/client_golang/prometheus"

// Conflict paths, the label values of version_conflicts_total.
const (
	pathLock       = "lock"
	pathOptimistic = "optimistic"
)

// Hold outcomes, the label values of booking_holds_total.
const (
	outcomeCreated     = "created"
	outcomeReplayed    = "replayed"
	outcomeSoldOut     = "sold_out"
	outcomeNotBookable = "not_bookable"
	outcomeSlotBusy    = "slot_busy"
	outcomeMismatch    = "idempotency_mismatch"
	outcomeInvalid     = "invalid"
	outcomeError       = "error"
)

// Metrics are booking's counters. A nil *Metrics records nothing.
type Metrics struct {
	holds            *prometheus.CounterVec
	fallbacks        prometheus.Counter
	versionConflicts *prometheus.CounterVec
	txDeadlines      prometheus.Counter
	chaosPauses      prometheus.Counter
}

// NewMetrics registers booking's counters with reg.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		holds: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "booking_holds_total",
			Help: "Hold requests by strategy and outcome.",
		}, []string{"strategy", "outcome"}),
		fallbacks: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "booking_fallback_total",
			Help: "Holds that fell back to optimistic locking because the lock backend was unavailable.",
		}),
		versionConflicts: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "version_conflicts_total",
			Help: "Conditional updates that matched fewer nights than read. path=lock means the lease was still held (A3).",
		}, []string{"path"}),
		txDeadlines: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "lock_tx_deadline_total",
			Help: "Hold transactions stopped by the TTL-1s guard before the lease could expire (A2).",
		}),
		chaosPauses: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "chaos_pauses_total",
			Help: "Simulated pauses between inventory read and update (X-Chaos-Pause, dev only).",
		}),
	}
	m.versionConflicts.WithLabelValues(pathLock)
	m.versionConflicts.WithLabelValues(pathOptimistic)
	reg.MustRegister(m.holds, m.fallbacks, m.versionConflicts, m.txDeadlines, m.chaosPauses)
	return m
}

func (m *Metrics) hold(strategy, outcome string) {
	if m != nil {
		m.holds.WithLabelValues(strategy, outcome).Inc()
	}
}

func (m *Metrics) fallback() {
	if m != nil {
		m.fallbacks.Inc()
	}
}

func (m *Metrics) versionConflict(path string) {
	if m != nil {
		m.versionConflicts.WithLabelValues(path).Inc()
	}
}

func (m *Metrics) txDeadline() {
	if m != nil {
		m.txDeadlines.Inc()
	}
}

func (m *Metrics) chaosPause() {
	if m != nil {
		m.chaosPauses.Inc()
	}
}
