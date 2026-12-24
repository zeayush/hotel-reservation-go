package lock

import (
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/zeayush/hotel-reservation-go/internal/platform/clock"
)

// Breaker defaults (PLAN.md §4).
const (
	DefaultBreakerThreshold = 3
	DefaultBreakerCooldown  = 10 * time.Second
)

// BreakerState is the circuit breaker's state. The values are the
// lock_breaker_state gauge's.
type BreakerState int

// Breaker states.
const (
	Closed   BreakerState = 0 // calls go to Redis
	HalfOpen BreakerState = 1 // one probe goes to Redis
	Open     BreakerState = 2 // calls fail fast with ErrUnavailable
)

func (s BreakerState) String() string {
	switch s {
	case Closed:
		return "closed"
	case HalfOpen:
		return "half-open"
	case Open:
		return "open"
	}
	return "unknown"
}

// Breaker stops a dead Redis from costing every booking a timeout:
//
//	closed ──threshold consecutive failures──► open ──cooldown──► half-open
//	half-open: one probe; success ► closed, failure ► open
//
// Only backend errors count as failures. Contention (a key already held) is a
// success: feeding it to the breaker would open it under a flash sale, exactly
// when the lock is most useful.
type Breaker struct {
	clock     clock.Clock
	threshold int
	cooldown  time.Duration

	mu       sync.Mutex
	state    BreakerState
	failures int
	openedAt time.Time
	probeAt  time.Time // when the current half-open probe was admitted
}

// NewBreaker returns a closed breaker. Zero threshold and cooldown take the
// defaults.
func NewBreaker(c clock.Clock, threshold int, cooldown time.Duration) *Breaker {
	if threshold <= 0 {
		threshold = DefaultBreakerThreshold
	}
	if cooldown <= 0 {
		cooldown = DefaultBreakerCooldown
	}
	return &Breaker{clock: c, threshold: threshold, cooldown: cooldown}
}

// Allow reports whether a call may go to Redis now. In half-open it admits one
// probe; if the probe never reports back (its caller went away), another is
// admitted after a further cooldown, so the breaker can't wedge half-open.
func (b *Breaker) Allow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.clock.Now()
	switch b.state {
	case Closed:
		return true
	case Open:
		if now.Sub(b.openedAt) < b.cooldown {
			return false
		}
		b.state, b.probeAt = HalfOpen, now
		return true
	case HalfOpen:
		if now.Sub(b.probeAt) < b.cooldown {
			return false // a probe is in flight
		}
		b.probeAt = now
		return true
	}
	return false
}

// Success records a call that reached Redis. It closes the breaker.
func (b *Breaker) Success() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.state, b.failures = Closed, 0
}

// Failure records a backend error.
func (b *Breaker) Failure() {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch b.state {
	case Closed:
		b.failures++
		if b.failures >= b.threshold {
			b.open()
		}
	case HalfOpen:
		b.open() // the probe failed
	case Open:
		// A call admitted before the breaker opened failed late: already open.
	}
}

func (b *Breaker) open() {
	b.state, b.openedAt, b.failures = Open, b.clock.Now(), 0
}

// State returns the current state. An open breaker whose cooldown has passed
// still reports Open until a caller is admitted as the probe.
func (b *Breaker) State() BreakerState {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state
}

// BreakerCollector exports b's state as the lock_breaker_state gauge
// (0 closed, 1 half-open, 2 open).
func BreakerCollector(b *Breaker) prometheus.Collector {
	return prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "lock_breaker_state",
		Help: "Redis lock circuit breaker: 0 closed, 1 half-open, 2 open.",
	}, func() float64 { return float64(b.State()) })
}
