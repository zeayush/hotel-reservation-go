package lock

import (
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/platform/clock"
	"github.com/zeayush/hotel-reservation-go/internal/testutil/redistest"
)

// PLAN.md §13 lock test 2: only the token's owner can release.
func TestRedis_OnlyOwnerReleases(t *testing.T) {
	t.Parallel()
	rdb := redistest.New(t)
	l := NewRedis(rdb, NewBreaker(clock.Real{}, 0, 0), clock.Real{}, nil)
	keys := Keys(42, []domain.Date{d1, d2})
	a, err := l.AcquireAll(t.Context(), keys, AcquireOptions{})
	if err != nil {
		t.Fatal(err)
	}
	n, err := l.release.Run(t.Context(), rdb, keys, "not-the-token").Int64()
	if err != nil || n != 0 {
		t.Fatalf("release with another token freed %d keys (err %v), want 0", n, err)
	}
	if held, err := a.Held(t.Context()); err != nil || !held {
		t.Errorf("A.Held = %v, %v after a foreign release", held, err)
	}
	// The keys carry the TTL.
	if ttl := rdb.PTTL(t.Context(), keys[0]).Val(); ttl <= 0 || ttl > DefaultTTL {
		t.Errorf("PTTL = %v, want within (0, %v]", ttl, DefaultTTL)
	}
}

// PLAN.md §13 lock test 6: Redis down → ErrUnavailable fast, the breaker
// opens, then half-opens and recovers.
func TestRedis_DownOpensBreakerAndRecovers(t *testing.T) {
	t.Parallel()
	bclock := clock.NewManual(time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC))
	breaker := NewBreaker(bclock, 3, 10*time.Second)
	m := NewMetrics(prometheus.NewRegistry())

	// Nothing listens on port 1: every call fails at dial.
	dead := redis.NewClient(&redis.Options{
		Addr:        "127.0.0.1:1",
		DialTimeout: 200 * time.Millisecond, ReadTimeout: 100 * time.Millisecond,
		WriteTimeout: 100 * time.Millisecond, PoolTimeout: 200 * time.Millisecond,
		MaxRetries: -1,
	})
	t.Cleanup(func() { _ = dead.Close() })
	l := NewRedis(dead, breaker, clock.Real{}, m)
	keys := Keys(42, []domain.Date{d1})

	for i := range 3 {
		start := time.Now()
		_, err := l.AcquireAll(t.Context(), keys, AcquireOptions{})
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("call %d: %v, want ErrUnavailable", i, err)
		}
		if d := time.Since(start); d > 300*time.Millisecond {
			t.Errorf("call %d took %v, want under 300ms", i, d)
		}
	}
	if s := breaker.State(); s != Open {
		t.Fatalf("breaker = %s after 3 failures, want open", s)
	}

	// Open: fail fast, no dial.
	start := time.Now()
	if _, err := l.AcquireAll(t.Context(), keys, AcquireOptions{}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("while open: %v", err)
	}
	if d := time.Since(start); d > 20*time.Millisecond {
		t.Errorf("open breaker took %v; it should not touch the network", d)
	}

	if testing.Short() {
		return // recovery needs a live Redis
	}
	// After the cooldown, a locker on a live Redis sharing the breaker is the
	// probe; its success closes the breaker.
	bclock.Advance(10 * time.Second)
	live := NewRedis(redistest.New(t), breaker, clock.Real{}, m)
	lease, err := live.AcquireAll(t.Context(), keys, AcquireOptions{})
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	_ = lease.Release(t.Context())
	if s := breaker.State(); s != Closed {
		t.Errorf("breaker = %s after a successful probe, want closed", s)
	}
}

// Contention must not feed the breaker (lock.go gotcha): a flash sale would
// otherwise switch everyone to the fallback.
func TestRedis_ContentionDoesNotOpenBreaker(t *testing.T) {
	t.Parallel()
	breaker := NewBreaker(clock.Real{}, 3, 10*time.Second)
	l := NewRedis(redistest.New(t), breaker, clock.Real{}, nil)
	keys := Keys(42, []domain.Date{d1})
	a, err := l.AcquireAll(t.Context(), keys, AcquireOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Release(t.Context()) }()
	for range 10 {
		if _, err := l.AcquireAll(t.Context(), keys, AcquireOptions{Wait: 0}); !errors.Is(err, ErrNotAcquired) {
			t.Fatalf("contended acquire: %v", err)
		}
	}
	if s := breaker.State(); s != Closed {
		t.Errorf("breaker = %s after contention, want closed", s)
	}
}
