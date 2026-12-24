package lock

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	promtest "github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/platform/clock"
	"github.com/zeayush/hotel-reservation-go/internal/testutil/redistest"
)

func TestMain(m *testing.M) { redistest.Main(m) }

// newLockerFunc builds a fresh, empty locker and its metrics.
type newLockerFunc func(t *testing.T) (Locker, *Metrics)

func newMemoryLocker(t *testing.T) (Locker, *Metrics) {
	m := NewMetrics(prometheus.NewRegistry())
	return NewMemory(clock.Real{}, m), m
}

func newRedisLocker(t *testing.T) (Locker, *Metrics) {
	m := NewMetrics(prometheus.NewRegistry())
	rdb := redistest.New(t)
	return NewRedis(rdb, NewBreaker(clock.Real{}, 0, 0), clock.Real{}, m), m
}

// The PLAN.md §13 lock tests, run against both implementations, so Memory
// can stand in for Redis in booking's unit tests.
func TestMemoryLocker(t *testing.T) { runLockerSuite(t, newMemoryLocker) }

func TestRedisLocker(t *testing.T) { runLockerSuite(t, newRedisLocker) }

var (
	d1 = domain.NewDate(2026, 12, 24)
	d2 = d1.AddDays(1)
	d3 = d1.AddDays(2)
)

func runLockerSuite(t *testing.T, newLocker newLockerFunc) {
	t.Run("MutualExclusion", func(t *testing.T) {
		t.Parallel()
		l, _ := newLocker(t)
		keys := Keys(42, []domain.Date{d1})
		// Overlap is detected with atomics, not by racing on a plain int: the
		// race detector can't see synchronisation that happens inside Redis,
		// so a plain int would be reported even when the lock works.
		var inside, overlaps, done atomic.Int32
		var wg sync.WaitGroup
		errs := make(chan error, 100)
		for range 100 {
			wg.Go(func() {
				lease, err := l.AcquireAll(t.Context(), keys, AcquireOptions{TTL: 5 * time.Second, Wait: 30 * time.Second})
				if err != nil {
					errs <- err
					return
				}
				if inside.Add(1) != 1 {
					overlaps.Add(1)
				}
				runtime.Gosched()
				inside.Add(-1)
				done.Add(1)
				if err := lease.Release(t.Context()); err != nil {
					errs <- err
				}
			})
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Error(err)
		}
		if n := overlaps.Load(); n != 0 {
			t.Errorf("%d holders overlapped", n)
		}
		if n := done.Load(); n != 100 {
			t.Errorf("%d holders completed, want 100", n)
		}
	})

	t.Run("ContentionIsNotAcquired", func(t *testing.T) {
		t.Parallel()
		l, _ := newLocker(t)
		keys := Keys(42, []domain.Date{d1})
		a, err := l.AcquireAll(t.Context(), keys, AcquireOptions{})
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		_, err = l.AcquireAll(t.Context(), keys, AcquireOptions{Wait: 50 * time.Millisecond})
		if !errors.Is(err, ErrNotAcquired) {
			t.Fatalf("B: %v, want ErrNotAcquired", err)
		}
		if waited := time.Since(start); waited < 50*time.Millisecond {
			t.Errorf("B gave up after %v, before its wait", waited)
		}
		if held, err := a.Held(t.Context()); err != nil || !held {
			t.Errorf("A.Held = %v, %v after B's failed attempt", held, err)
		}
	})

	t.Run("TTLExpiry", func(t *testing.T) {
		t.Parallel()
		l, m := newLocker(t)
		keys := Keys(42, []domain.Date{d1})
		a, err := l.AcquireAll(t.Context(), keys, AcquireOptions{TTL: 100 * time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(150 * time.Millisecond)
		b, err := l.AcquireAll(t.Context(), keys, AcquireOptions{})
		if err != nil {
			t.Fatalf("B after A's TTL: %v", err)
		}
		defer func() { _ = b.Release(t.Context()) }()

		if held, err := a.Held(t.Context()); err != nil || held {
			t.Errorf("A.Held = %v, %v, want false", held, err)
		}
		if err := a.Release(t.Context()); !errors.Is(err, ErrLockLost) {
			t.Errorf("A.Release = %v, want ErrLockLost", err)
		}
		// Held and Release both found out; the lease is counted once (A3).
		if got := promtest.ToFloat64(m.lost); got != 1 {
			t.Errorf("lock_lost_total = %v, want 1", got)
		}
		// A's release must not have freed B's key.
		if held, err := b.Held(t.Context()); err != nil || !held {
			t.Errorf("B.Held = %v, %v after A's release", held, err)
		}
	})

	t.Run("MultiKeyAllOrNothing", func(t *testing.T) {
		t.Parallel()
		l, _ := newLocker(t)
		mid, err := l.AcquireAll(t.Context(), Keys(42, []domain.Date{d2}), AcquireOptions{})
		if err != nil {
			t.Fatal(err)
		}
		_, err = l.AcquireAll(t.Context(), Keys(42, []domain.Date{d1, d2, d3}), AcquireOptions{Wait: 0})
		if !errors.Is(err, ErrNotAcquired) {
			t.Fatalf("acquire d1..d3 while d2 held: %v", err)
		}
		// d1 and d3 must be free: no partial hold was left behind.
		outer, err := l.AcquireAll(t.Context(), Keys(42, []domain.Date{d1, d3}), AcquireOptions{Wait: 0})
		if err != nil {
			t.Fatalf("d1, d3 after the failed multi-key acquire: %v", err)
		}
		_ = outer.Release(t.Context())
		_ = mid.Release(t.Context())
	})

	t.Run("Extend", func(t *testing.T) {
		t.Parallel()
		l, _ := newLocker(t)
		keys := Keys(42, []domain.Date{d1, d2})
		a, err := l.AcquireAll(t.Context(), keys, AcquireOptions{TTL: 200 * time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		before := a.Deadline()
		time.Sleep(100 * time.Millisecond)
		if err := a.Extend(t.Context(), 300*time.Millisecond); err != nil {
			t.Fatalf("owner Extend: %v", err)
		}
		if !a.Deadline().After(before) {
			t.Error("Extend did not move the deadline")
		}
		time.Sleep(150 * time.Millisecond) // past the original TTL, inside the extended one
		if held, err := a.Held(t.Context()); err != nil || !held {
			t.Fatalf("Held after extend = %v, %v", held, err)
		}
		time.Sleep(250 * time.Millisecond) // past the extended TTL
		if err := a.Extend(t.Context(), time.Second); !errors.Is(err, ErrLockLost) {
			t.Errorf("Extend after expiry = %v, want ErrLockLost", err)
		}
	})

	t.Run("HeldAfterTakeover", func(t *testing.T) {
		t.Parallel()
		l, _ := newLocker(t)
		keys := Keys(42, []domain.Date{d1, d2})
		a, err := l.AcquireAll(t.Context(), keys, AcquireOptions{TTL: 100 * time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		if held, err := a.Held(t.Context()); err != nil || !held {
			t.Fatalf("Held while held = %v, %v", held, err)
		}
		time.Sleep(150 * time.Millisecond)
		// Another owner takes one of the two keys.
		b, err := l.AcquireAll(t.Context(), Keys(42, []domain.Date{d2}), AcquireOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = b.Release(t.Context()) }()
		if held, err := a.Held(t.Context()); err != nil || held {
			t.Errorf("Held after takeover = %v, %v, want false", held, err)
		}
	})

	t.Run("ReleaseIsIdempotent", func(t *testing.T) {
		t.Parallel()
		l, m := newLocker(t)
		keys := Keys(42, []domain.Date{d1})
		a, err := l.AcquireAll(t.Context(), keys, AcquireOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if err := a.Release(t.Context()); err != nil {
			t.Fatal(err)
		}
		// A second holder takes the key; A's second Release must not touch it.
		b, err := l.AcquireAll(t.Context(), keys, AcquireOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if err := a.Release(t.Context()); err != nil {
			t.Errorf("second Release = %v, want the first's nil", err)
		}
		if held, _ := b.Held(t.Context()); !held {
			t.Error("A's second Release freed B's key")
		}
		if got := promtest.ToFloat64(m.lost); got != 0 {
			t.Errorf("lock_lost_total = %v, want 0", got)
		}
	})

	t.Run("ReleaseDetachedIgnoresCancel", func(t *testing.T) {
		t.Parallel()
		l, _ := newLocker(t)
		keys := Keys(42, []domain.Date{d1})
		ctx, cancel := context.WithCancel(t.Context())
		a, err := l.AcquireAll(ctx, keys, AcquireOptions{})
		if err != nil {
			t.Fatal(err)
		}
		cancel()
		if err := ReleaseDetached(ctx, a); err != nil {
			t.Fatalf("ReleaseDetached with a cancelled ctx: %v", err)
		}
		if _, err := l.AcquireAll(t.Context(), keys, AcquireOptions{Wait: 0}); err != nil {
			t.Errorf("key still held after ReleaseDetached: %v", err)
		}
	})
}

func TestKeys(t *testing.T) {
	t.Parallel()
	got := Keys(42, []domain.Date{d3, d1, d2, d1})
	want := []string{
		"lock:inv:{rt:42}:2026-12-24",
		"lock:inv:{rt:42}:2026-12-25",
		"lock:inv:{rt:42}:2026-12-26",
	}
	if len(got) != len(want) {
		t.Fatalf("Keys = %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("Keys[%d] = %s, want %s", i, got[i], want[i])
		}
	}
}

func TestPrepareRejectsCrossSlotKeys(t *testing.T) {
	t.Parallel()
	mixed := append(Keys(1, []domain.Date{d1}), Keys(2, []domain.Date{d1})...)
	if _, err := prepare(mixed); err == nil {
		t.Error("keys of two room types: want a CROSSSLOT error")
	}
	if _, err := prepare([]string{"no-tag"}); err == nil {
		t.Error("key without a hash tag: want an error")
	}
	if _, err := prepare(nil); err == nil {
		t.Error("no keys: want an error")
	}
}
