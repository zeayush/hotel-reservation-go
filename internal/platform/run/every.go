// Package run holds the helper every background loop uses: the reaper, the
// outbox dispatcher, reminders, refunds and the waitlist sweep.
package run

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"runtime/debug"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Metrics counts loop errors and times loop iterations, labelled by loop name.
type Metrics struct {
	errors   *prometheus.CounterVec
	duration *prometheus.HistogramVec
}

// NewMetrics registers the loop metrics with reg.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		errors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "loop_errors_total",
			Help: "Background loop iterations that returned an error or panicked.",
		}, []string{"loop"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "loop_duration_seconds",
			Help:    "Duration of one background loop iteration.",
			Buckets: []float64{.001, .005, .01, .05, .1, .25, .5, 1, 2.5, 5, 10, 30},
		}, []string{"loop"}),
	}
	reg.MustRegister(m.errors, m.duration)
	return m
}

// Every runs fn every interval until ctx is done, then returns nil.
//
// The first run starts after a random delay in [0, interval), so replicas that
// start together don't run in lockstep. An error or a panic from fn is logged and
// counted, and the loop carries on: a background loop must never crash the
// process or stop silently. Failures caused by ctx being cancelled (shutdown)
// are not counted.
//
// If fn takes longer than interval, the ticker drops the missed ticks rather than
// queueing them, so runs never overlap and a slow iteration is followed by at
// most one immediate run.
func Every(ctx context.Context, name string, interval time.Duration,
	log *slog.Logger, m *Metrics, fn func(context.Context) error,
) error {
	if interval <= 0 {
		return fmt.Errorf("run.Every(%s): interval must be positive, got %s", name, interval)
	}
	log = log.With("loop", name)

	jitter := time.NewTimer(rand.N(interval)) //nolint:gosec // scheduling jitter, not security
	defer jitter.Stop()
	select {
	case <-ctx.Done():
		return nil
	case <-jitter.C:
	}

	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		start := time.Now()
		if err := safe(ctx, fn); err != nil && ctx.Err() == nil {
			m.errors.WithLabelValues(name).Inc()
			log.Error("loop iteration failed", slog.String("err", err.Error()))
		}
		m.duration.WithLabelValues(name).Observe(time.Since(start).Seconds())

		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// safe calls fn and converts a panic into an error carrying the stack.
func safe(ctx context.Context, fn func(context.Context) error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v\n%s", r, debug.Stack())
		}
	}()
	return fn(ctx)
}
