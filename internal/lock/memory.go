package lock

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/zeayush/hotel-reservation-go/internal/platform/clock"
)

// Memory is an in-process Locker for unit tests of code that takes leases. It
// has Redis's semantics (all-or-nothing, TTL expiry, token ownership, Held)
// with time from the injected clock. It is not distributed: never use it in a
// binary.
//
// With a clock.Manual, Wait only elapses when the test advances the clock; use
// Wait 0 for an immediate answer.
type Memory struct {
	clock clock.Clock
	m     *Metrics

	mu          sync.Mutex
	held        map[string]memEntry
	unavailable bool
}

type memEntry struct {
	token   string
	expires time.Time
}

var _ Locker = (*Memory)(nil)

// NewMemory returns an empty Memory locker. m may be nil.
func NewMemory(c clock.Clock, m *Metrics) *Memory {
	return &Memory{clock: c, m: m, held: make(map[string]memEntry)}
}

// SetUnavailable makes every call fail with ErrUnavailable, as a dead Redis
// would, so tests can drive the optimistic fallback.
func (l *Memory) SetUnavailable(down bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.unavailable = down
}

// Expire drops every key, as if every TTL had passed. Tests use it to simulate
// a lease lost mid-transaction without waiting.
func (l *Memory) Expire() {
	l.mu.Lock()
	defer l.mu.Unlock()
	clear(l.held)
}

// AcquireAll implements Locker.
func (l *Memory) AcquireAll(ctx context.Context, keys []string, opt AcquireOptions) (Lease, error) {
	keys, err := prepare(keys)
	if err != nil {
		return nil, err
	}
	opt = opt.withDefaults()
	token := newToken()
	deadline := l.clock.Now().Add(opt.Wait)
	backoff := backoffStart
	for {
		ok, err := l.tryAcquire(keys, token, opt.TTL)
		if err != nil {
			return nil, err
		}
		if ok {
			l.m.incAcquired()
			lease := &memLease{l: l, leaseBase: leaseBase{keys: keys, token: token, m: l.m}}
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

func (l *Memory) tryAcquire(keys []string, token string, ttl time.Duration) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.unavailable {
		return false, fmt.Errorf("%w: memory locker set unavailable", ErrUnavailable)
	}
	now := l.clock.Now()
	for _, k := range keys {
		if _, ok := l.liveLocked(k, now); ok {
			return false, nil
		}
	}
	for _, k := range keys {
		l.held[k] = memEntry{token: token, expires: now.Add(ttl)}
	}
	return true, nil
}

// liveLocked returns k's entry if it hasn't expired. l.mu must be held.
func (l *Memory) liveLocked(k string, now time.Time) (memEntry, bool) {
	e, ok := l.held[k]
	if !ok {
		return memEntry{}, false
	}
	if !now.Before(e.expires) {
		delete(l.held, k)
		return memEntry{}, false
	}
	return e, true
}

// ownedLocked counts the keys still holding token. l.mu must be held.
func (l *Memory) ownedLocked(keys []string, token string) int {
	now := l.clock.Now()
	n := 0
	for _, k := range keys {
		if e, ok := l.liveLocked(k, now); ok && e.token == token {
			n++
		}
	}
	return n
}

type memLease struct {
	leaseBase
	l *Memory
}

func (r *memLease) Extend(_ context.Context, ttl time.Duration) error {
	r.l.mu.Lock()
	defer r.l.mu.Unlock()
	if r.l.unavailable {
		return fmt.Errorf("%w: memory locker set unavailable", ErrUnavailable)
	}
	if r.l.ownedLocked(r.keys, r.token) != len(r.keys) {
		r.markLost()
		return ErrLockLost
	}
	now := r.l.clock.Now()
	for _, k := range r.keys {
		r.l.held[k] = memEntry{token: r.token, expires: now.Add(ttl)}
	}
	r.setDeadline(now.Add(ttl))
	return nil
}

func (r *memLease) Release(context.Context) error {
	return r.releaseOnce(func() error {
		r.l.mu.Lock()
		defer r.l.mu.Unlock()
		if r.l.unavailable {
			return fmt.Errorf("%w: memory locker set unavailable", ErrUnavailable)
		}
		n := r.l.ownedLocked(r.keys, r.token)
		for _, k := range r.keys {
			if e, ok := r.l.held[k]; ok && e.token == r.token {
				delete(r.l.held, k)
			}
		}
		if n < len(r.keys) {
			r.markLost()
			return fmt.Errorf("%w: released %d of %d keys", ErrLockLost, n, len(r.keys))
		}
		return nil
	})
}

func (r *memLease) Held(context.Context) (bool, error) {
	r.l.mu.Lock()
	defer r.l.mu.Unlock()
	if r.l.unavailable {
		return false, fmt.Errorf("%w: memory locker set unavailable", ErrUnavailable)
	}
	if r.l.ownedLocked(r.keys, r.token) != len(r.keys) {
		r.markLost()
		return false, nil
	}
	return true, nil
}
