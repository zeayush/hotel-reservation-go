package lock

import (
	"context"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// leaseBase is the bookkeeping both lease types share: release-once and
// lost-counted-once (A3).
type leaseBase struct {
	keys  []string
	token string
	m     *Metrics

	mu         sync.Mutex
	deadline   time.Time
	released   bool
	releaseErr error

	lostCounted atomic.Bool
}

func (b *leaseBase) Keys() []string { return slices.Clone(b.keys) }

func (b *leaseBase) Token() string { return b.token }

func (b *leaseBase) Deadline() time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.deadline
}

func (b *leaseBase) setDeadline(t time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.deadline = t
}

// markLost counts lock_lost_total once per lease, whether Held, Extend or
// Release finds out first (A3).
func (b *leaseBase) markLost() {
	if b.lostCounted.CompareAndSwap(false, true) {
		b.m.incLost()
	}
}

// releaseOnce runs fn the first time and returns its result on every call.
// A failed release isn't retried: the keys expire with their TTL anyway.
func (b *leaseBase) releaseOnce(fn func() error) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.released {
		b.released, b.releaseErr = true, fn()
	}
	return b.releaseErr
}

// Acquire-loop backoff (PLAN.md §4): full jitter, 5ms doubling to 100ms.
const (
	backoffStart = 5 * time.Millisecond
	backoffMax   = 100 * time.Millisecond
)

// sleepJitter sleeps a uniformly random duration in [0, d), or until ctx ends.
func sleepJitter(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(rand.N(d)) //nolint:gosec // jitter, not security
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
