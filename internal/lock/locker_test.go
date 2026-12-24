package lock

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/platform/clock"
	"github.com/zeayush/hotel-reservation-go/internal/testutil/redistest"
)

func TestMain(m *testing.M) { redistest.Main(m) }

// newLockerFunc builds a fresh, empty locker.
type newLockerFunc func(t *testing.T) Locker

func newMemoryLocker(*testing.T) Locker { return NewMemory(clock.Real{}) }

func newRedisLocker(t *testing.T) Locker { return NewRedis(redistest.New(t), clock.Real{}) }

// The IMPLEMENTATION_PLAN.md §12 lock tests, run against both implementations, so Memory
// can stand in for Redis in booking's unit tests.
func TestMemoryLocker(t *testing.T) { runLockerSuite(t, newMemoryLocker) }

func TestRedisLocker(t *testing.T) { runLockerSuite(t, newRedisLocker) }

var (
	d1 = domain.NewDate(2026, 12, 24)
	d2 = d1.AddDays(1)
	d3 = d1.AddDays(2)
)

// taken reports whether any of keys is held: an immediate acquire fails with
// ErrNotAcquired. A successful probe is released at once.
func taken(t *testing.T, l Locker, keys []string) bool {
	t.Helper()
	probe, err := l.AcquireAll(t.Context(), keys, AcquireOptions{Wait: 0})
	if err == nil {
		_ = probe.Release(t.Context())
		return false
	}
	if !errors.Is(err, ErrNotAcquired) {
		t.Fatalf("probe: %v", err)
	}
	return true
}

func runLockerSuite(t *testing.T, newLocker newLockerFunc) {
	t.Run("MutualExclusion", func(t *testing.T) {
		t.Parallel()
		l := newLocker(t)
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
		l := newLocker(t)
		keys := Keys(42, []domain.Date{d1})
		a, err := l.AcquireAll(t.Context(), keys, AcquireOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = a.Release(t.Context()) }()
		start := time.Now()
		_, err = l.AcquireAll(t.Context(), keys, AcquireOptions{Wait: 50 * time.Millisecond})
		if !errors.Is(err, ErrNotAcquired) {
			t.Fatalf("B: %v, want ErrNotAcquired", err)
		}
		if waited := time.Since(start); waited < 50*time.Millisecond {
			t.Errorf("B gave up after %v, before its wait", waited)
		}
	})

	t.Run("TTLExpiry", func(t *testing.T) {
		t.Parallel()
		l := newLocker(t)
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

		if err := a.Release(t.Context()); !errors.Is(err, ErrLockLost) {
			t.Errorf("A.Release = %v, want ErrLockLost", err)
		}
		// A's release must not have freed B's key.
		if !taken(t, l, keys) {
			t.Error("A's late Release freed B's key")
		}
	})

	t.Run("MultiKeyAllOrNothing", func(t *testing.T) {
		t.Parallel()
		l := newLocker(t)
		mid, err := l.AcquireAll(t.Context(), Keys(42, []domain.Date{d2}), AcquireOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = mid.Release(t.Context()) }()
		_, err = l.AcquireAll(t.Context(), Keys(42, []domain.Date{d1, d2, d3}), AcquireOptions{Wait: 0})
		if !errors.Is(err, ErrNotAcquired) {
			t.Fatalf("acquire d1..d3 while d2 held: %v", err)
		}
		// d1 and d3 must be free: no partial hold was left behind.
		if taken(t, l, Keys(42, []domain.Date{d1, d3})) {
			t.Error("the failed multi-key acquire left d1 or d3 held")
		}
	})

	t.Run("ReleaseIsIdempotent", func(t *testing.T) {
		t.Parallel()
		l := newLocker(t)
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
		defer func() { _ = b.Release(t.Context()) }()
		if err := a.Release(t.Context()); err != nil {
			t.Errorf("second Release = %v, want the first's nil", err)
		}
		if !taken(t, l, keys) {
			t.Error("A's second Release freed B's key")
		}
	})

	t.Run("ReleaseDetachedIgnoresCancel", func(t *testing.T) {
		t.Parallel()
		l := newLocker(t)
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
		if taken(t, l, keys) {
			t.Error("key still held after ReleaseDetached")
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
