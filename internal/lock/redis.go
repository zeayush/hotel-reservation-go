package lock

import (
	"context"
	"embed"
	"fmt"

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

// Redis is the Redis-backed Locker (IMPLEMENTATION_PLAN.md §5.2): SET NX PX on every key of a
// stay, in one Lua script so a stay never holds some of its nights.
type Redis struct {
	rdb   redis.Scripter
	clock clock.Clock

	acquire, release *redis.Script
}

var _ Locker = (*Redis)(nil)

// NewRedis returns a Locker on rdb.
func NewRedis(rdb redis.Scripter, c clock.Clock) *Redis {
	if rdb == nil || c == nil {
		panic("lock.NewRedis: missing dependency")
	}
	return &Redis{
		rdb: rdb, clock: c,
		acquire: loadScript("acquire_all.lua"),
		release: loadScript("release_all.lua"),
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
			return &redisLease{l: l, leaseBase: leaseBase{keys: keys, token: token}}, nil
		}
		if !l.clock.Now().Before(deadline) {
			return nil, ErrNotAcquired
		}
		if err := sleepJitter(ctx, backoff); err != nil {
			return nil, err
		}
		backoff = min(backoff*2, backoffMax)
	}
}

// run executes a script. A script's own "no" (0) is a successful call. An
// error caused by ctx ending is the caller's and is returned as is; any other
// error is ErrUnavailable.
func (l *Redis) run(ctx context.Context, s *redis.Script, keys []string, args ...any) (int64, error) {
	n, err := s.Run(ctx, l.rdb, keys, args...).Int64()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, ctxErr
		}
		return 0, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	return n, nil
}

type redisLease struct {
	leaseBase
	l *Redis
}

func (r *redisLease) Release(ctx context.Context) error {
	return r.releaseOnce(func() error {
		n, err := r.l.run(ctx, r.l.release, r.keys, r.token)
		if err != nil {
			return err // the keys expire with their TTL
		}
		if n < int64(len(r.keys)) {
			return fmt.Errorf("%w: released %d of %d keys", ErrLockLost, n, len(r.keys))
		}
		return nil
	})
}
