package lock

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zeayush/hotel-reservation-go/internal/platform/clock"
)

func newTestBreaker() (*Breaker, *clock.Manual) {
	c := clock.NewManual(time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC))
	return NewBreaker(c, 3, 10*time.Second), c
}

func TestBreaker_Transitions(t *testing.T) {
	t.Parallel()
	b, c := newTestBreaker()

	// Two failures, then a success: the count resets.
	b.Failure()
	b.Failure()
	b.Success()
	b.Failure()
	b.Failure()
	if b.State() != Closed || !b.Allow() {
		t.Fatalf("state = %s; failures must be consecutive", b.State())
	}

	b.Failure() // third consecutive
	if b.State() != Open {
		t.Fatalf("state = %s, want open", b.State())
	}
	if b.Allow() {
		t.Error("open breaker allowed a call")
	}

	c.Advance(9 * time.Second)
	if b.Allow() {
		t.Error("allowed before the cooldown")
	}
	c.Advance(time.Second)
	if !b.Allow() {
		t.Fatal("cooldown over: want the probe admitted")
	}
	if b.State() != HalfOpen {
		t.Fatalf("state = %s, want half-open", b.State())
	}
	if b.Allow() {
		t.Error("half-open admitted a second probe")
	}

	b.Failure() // the probe failed
	if b.State() != Open || b.Allow() {
		t.Fatalf("state = %s after a failed probe, want open", b.State())
	}

	c.Advance(10 * time.Second)
	if !b.Allow() {
		t.Fatal("want a second probe")
	}
	b.Success()
	if b.State() != Closed || !b.Allow() {
		t.Errorf("state = %s after a successful probe, want closed", b.State())
	}
}

func TestBreaker_HalfOpenAdmitsOneProbe(t *testing.T) {
	t.Parallel()
	b, c := newTestBreaker()
	for range 3 {
		b.Failure()
	}
	c.Advance(10 * time.Second)

	var admitted atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 50 {
		wg.Go(func() {
			<-start
			if b.Allow() {
				admitted.Add(1)
			}
		})
	}
	close(start)
	wg.Wait()
	if n := admitted.Load(); n != 1 {
		t.Errorf("%d probes admitted, want 1", n)
	}
}

// A probe whose caller never reports back mustn't wedge the breaker half-open.
func TestBreaker_AbandonedProbe(t *testing.T) {
	t.Parallel()
	b, c := newTestBreaker()
	for range 3 {
		b.Failure()
	}
	c.Advance(10 * time.Second)
	if !b.Allow() {
		t.Fatal("want the probe")
	}
	// No Success or Failure follows.
	c.Advance(10 * time.Second)
	if !b.Allow() {
		t.Error("abandoned probe: want another admitted after a cooldown")
	}
}
