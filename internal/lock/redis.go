package lock

import (
	"context"
	"embed"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/zeayush/hotel-reservation-go/internal/platform/clock"
)

//go:embed scripts/*.lua
var scriptFS embed.FS

func loadScript(name string) *redis.Script {
	src, err := scriptFS.ReadFile("scripts/" + name)
	if err != nil {
		panic(fmt.Sprintf("lock: embedded script %s: %v", name, err)) // a build bug
	}
	// redis.Script runs EVALSHA and falls back to EVAL on NOSCRIPT, so a Redis
	// restart (which empties the script cache) costs one round trip.
	return redis.NewScript(string(src))
}

// Redis is the Redis-backed Locker (PLAN.md §4).
type Redis struct {
	rdb     redis.Scripter
	breaker *Breaker
	clock   clock.Clock
	m       *Metrics

	acquire, release, extend, owned *redis.Script
}

var _ Locker = (*Redis)(nil)

// NewRedis returns a Locker on rdb. b and m may be shared with metrics and
// /readyz; m may be nil.
func NewRedis(rdb redis.Scripter, b *Breaker, c clock.Clock, m *Metrics) *Redis {
	if rdb == nil || b == nil || c == nil {
		panic("lock.NewRedis: missing dependency")
	}
	return &Redis{
		rdb: rdb, breaker: b, clock: c, m: m,
		acquire: loadScript("acquire_all.lua"),
		release: loadScript("release_all.lua"),
		extend:  loadScript("extend_all.lua"),
		owned:   loadScript("owned_all.lua"),
	}
}

// AcquireAll implements Locker.
func (l *Redis) AcquireAll(ctx context.Context, keys []string, opt AcquireOptions) (Lease, error) {
	keys, err := prepare(keys)
	if err != nil {
		return nil, err
	}
	opt = opt.withDefaults()
	token := newToken()
	deadline := l.clock.Now().Add(opt.Wait)
	backoff := backoffStart
	for {
		ok, err := l.run(ctx, l.acquire, keys, token, opt.TTL.Milliseconds())
		if err != nil {
			return nil, err
		}
		if ok == 1 {
			l.m.incAcquired()
			lease := &redisLease{l: l, leaseBase: leaseBase{keys: keys, token: token, m: l.m}}
			lease.setDeadline(l.clock.Now().Add(opt.TTL))
			return lease, nil
		}
		l.m.incContended()
		if !l.clock.Now().Before(deadline) {
			return nil, ErrNotAcquired
		}
		if err := sleepJitter(ctx, backoff); err != nil {
			return nil, err
		}
		backoff = min(backoff*2, backoffMax)
	}
}

// run executes a script through the breaker. A script's own "no" (0) is a
// successful call; only Redis errors count against the breaker. An error
// caused by ctx ending is the caller's, not Redis's, and doesn't count.
func (l *Redis) run(ctx context.Context, s *redis.Script, keys []string, args ...any) (int64, error) {
	if !l.breaker.Allow() {
		return 0, fmt.Errorf("%w: breaker open", ErrUnavailable)
	}
	n, err := s.Run(ctx, l.rdb, keys, args...).Int64()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, ctxErr
		}
		l.breaker.Failure()
		l.m.incBackendError()
		return 0, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	l.breaker.Success()
	return n, nil
}

type redisLease struct {
	leaseBase
	l *Redis
}

func (r *redisLease) Extend(ctx context.Context, ttl time.Duration) error {
	ok, err := r.l.run(ctx, r.l.extend, r.keys, r.token, ttl.Milliseconds())
	if err != nil {
		return err
	}
	if ok != 1 {
		r.markLost()
		return ErrLockLost
	}
	r.setDeadline(r.l.clock.Now().Add(ttl))
	return nil
}

func (r *redisLease) Release(ctx context.Context) error {
	return r.releaseOnce(func() error {
		n, err := r.l.run(ctx, r.l.release, r.keys, r.token)
		if err != nil {
			return err // the keys expire with their TTL
		}
		if n < int64(len(r.keys)) {
			r.markLost()
			return fmt.Errorf("%w: released %d of %d keys", ErrLockLost, n, len(r.keys))
		}
		return nil
	})
}

func (r *redisLease) Held(ctx context.Context) (bool, error) {
	ok, err := r.l.run(ctx, r.l.owned, r.keys, r.token)
	if err != nil {
		return false, err
	}
	if ok != 1 {
		r.markLost()
		return false, nil
	}
	return true, nil
}
