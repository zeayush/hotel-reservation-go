package lock

import (
	"errors"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/platform/clock"
	"github.com/zeayush/hotel-reservation-go/internal/testutil/redistest"
)

// IMPLEMENTATION_PLAN.md §12: only the token's owner can release.
func TestRedis_OnlyOwnerReleases(t *testing.T) {
	t.Parallel()
	rdb := redistest.New(t)
	l := NewRedis(rdb, clock.Real{})
	keys := Keys(42, []domain.Date{d1, d2})
	a, err := l.AcquireAll(t.Context(), keys, AcquireOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Release(t.Context()) }()
	n, err := l.release.Run(t.Context(), rdb, keys, "not-the-token").Int64()
	if err != nil || n != 0 {
		t.Fatalf("release with another token freed %d keys (err %v), want 0", n, err)
	}
	for _, k := range keys {
		if got := rdb.Get(t.Context(), k).Val(); got != a.Token() {
			t.Errorf("%s = %q after a foreign release, want A's token", k, got)
		}
	}
	// The keys carry the TTL.
	if ttl := rdb.PTTL(t.Context(), keys[0]).Val(); ttl <= 0 || ttl > DefaultTTL {
		t.Errorf("PTTL = %v, want within (0, %v]", ttl, DefaultTTL)
	}
}

// Redis down → ErrUnavailable, so booking can fall back to optimistic
// locking.
func TestRedis_DownIsUnavailable(t *testing.T) {
	t.Parallel()
	// Nothing listens on port 1: every call fails at dial.
	dead := redis.NewClient(&redis.Options{
		Addr:        "127.0.0.1:1",
		DialTimeout: 200 * time.Millisecond, ReadTimeout: 100 * time.Millisecond,
		WriteTimeout: 100 * time.Millisecond, PoolTimeout: 200 * time.Millisecond,
		MaxRetries: -1,
	})
	t.Cleanup(func() { _ = dead.Close() })
	l := NewRedis(dead, clock.Real{})
	_, err := l.AcquireAll(t.Context(), Keys(42, []domain.Date{d1}), AcquireOptions{})
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("AcquireAll on a dead Redis: %v, want ErrUnavailable", err)
	}
}
