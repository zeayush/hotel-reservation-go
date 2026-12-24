package run

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func discard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestEvery_RunsOnEachTickAndStopsOnCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		m := NewMetrics(prometheus.NewRegistry())
		var n atomic.Int32
		done := make(chan error, 1)
		go func() {
			done <- Every(ctx, "test", time.Second, discard(), m, func(context.Context) error {
				n.Add(1)
				return nil
			})
		}()

		// Jitter < 1s, then one run per second: after 3.5s there have been 3 or 4.
		time.Sleep(3500 * time.Millisecond)
		synctest.Wait()
		if got := n.Load(); got < 3 || got > 4 {
			t.Errorf("runs after 3.5s = %d, want 3 or 4", got)
		}
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Every returned %v", err)
		}
	})
}

func TestEvery_ErrorsAndPanicsAreCountedNotFatal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		m := NewMetrics(prometheus.NewRegistry())
		var n atomic.Int32
		done := make(chan error, 1)
		go func() {
			done <- Every(ctx, "flaky", time.Second, discard(), m, func(context.Context) error {
				switch n.Add(1) {
				case 1:
					return errors.New("boom")
				case 2:
					panic("kaboom")
				}
				return nil
			})
		}()

		time.Sleep(3500 * time.Millisecond)
		synctest.Wait()
		cancel()
		<-done
		if got := testutil.ToFloat64(m.errors.WithLabelValues("flaky")); got != 2 {
			t.Errorf("loop_errors_total = %v, want 2", got)
		}
		if n.Load() < 3 {
			t.Errorf("the loop stopped after a failure: %d runs", n.Load())
		}
	})
}

func TestEvery_RejectsNonPositiveInterval(t *testing.T) {
	t.Parallel()
	err := Every(t.Context(), "bad", 0, discard(), NewMetrics(prometheus.NewRegistry()),
		func(context.Context) error { return nil })
	if err == nil {
		t.Error("want an error")
	}
}
