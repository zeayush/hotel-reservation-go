// Package lock is the distributed lock per slot (curriculum: "Redis SET NX
// with TTL"): a lease over the (room type, night) keys of a stay, taken all
// or nothing.
//
// The lock keeps concurrent bookers of the same nights out of each other's
// way. Correctness still comes from the database: the version check on the
// inventory rows and the CHECK constraint (System Design Interview Vol 2,
// ch. 7, "concurrency issues"). A lease can expire under a slow holder, so
// the booking code never trusts it alone.
package lock

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

// Errors returned by Locker and Lease.
var (
	// ErrNotAcquired is contention: another holder kept a key for the whole
	// wait. The caller answers SLOT_BUSY.
	ErrNotAcquired = errors.New("lock: not acquired within wait time")
	// ErrUnavailable means Redis failed. The caller falls back to optimistic
	// locking (curriculum: "optimistic locking with version counter as
	// fallback").
	ErrUnavailable = errors.New("lock: backend unavailable")
	// ErrLockLost means the lease expired before Release, or another holder
	// owns a key now.
	ErrLockLost = errors.New("lock: lease no longer held")
)

// Defaults (IMPLEMENTATION_PLAN.md §11).
const (
	DefaultTTL  = 5 * time.Second
	DefaultWait = 2 * time.Second
	// releaseTimeout bounds ReleaseDetached.
	releaseTimeout = 500 * time.Millisecond
)

// AcquireOptions tune one AcquireAll call. Zero values take the defaults.
type AcquireOptions struct {
	TTL  time.Duration // lease length
	Wait time.Duration // how long to keep retrying under contention
}

func (o AcquireOptions) withDefaults() AcquireOptions {
	if o.TTL <= 0 {
		o.TTL = DefaultTTL
	}
	if o.Wait < 0 {
		o.Wait = 0
	}
	return o
}

// Locker acquires leases.
type Locker interface {
	// AcquireAll takes every key or none. It returns ErrNotAcquired after
	// opt.Wait of contention, ErrUnavailable if the backend is down, and the
	// context's error if ctx ends first.
	AcquireAll(ctx context.Context, keys []string, opt AcquireOptions) (Lease, error)
}

// Lease is a held set of keys. Methods are safe for concurrent use.
type Lease interface {
	// Keys returns the keys, sorted.
	Keys() []string
	// Token is the random value stored under every key.
	Token() string
	// Release deletes the keys this lease still holds. If it held fewer than
	// all of them, the lease had expired: ErrLockLost. Release is idempotent:
	// later calls return the first call's result.
	Release(ctx context.Context) error
}

// Keys returns the sorted slot keys for a stay: lock:inv:{rt:<id>}:<date>.
// The {rt:<id>} hash tag puts every night of a room type in one Redis Cluster
// slot, so the multi-key scripts work in cluster mode.
func Keys(roomTypeID int64, nights []domain.Date) []string {
	keys := make([]string, len(nights))
	for i, d := range nights {
		keys[i] = fmt.Sprintf("lock:inv:{rt:%d}:%s", roomTypeID, d)
	}
	// YYYY-MM-DD sorts lexically in date order, and the prefix is shared, so
	// this is date order: the global lock order (IMPLEMENTATION_PLAN.md §5.3).
	slices.Sort(keys)
	return slices.Compact(keys)
}

// ReleaseDetached releases l even if ctx is already cancelled, within 500ms:
// a request that timed out must still free its slots.
func ReleaseDetached(ctx context.Context, l Lease) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
	defer cancel()
	return l.Release(ctx)
}

// prepare returns a sorted, de-duplicated copy of keys, and checks that they
// share one hash tag.
func prepare(keys []string) ([]string, error) {
	if len(keys) == 0 {
		return nil, errors.New("lock: no keys")
	}
	out := slices.Clone(keys)
	slices.Sort(out)
	out = slices.Compact(out)
	tag := hashTag(out[0])
	if tag == "" {
		return nil, fmt.Errorf("lock: key %q has no {hash tag}", out[0])
	}
	for _, k := range out[1:] {
		if hashTag(k) != tag {
			return nil, fmt.Errorf("lock: keys %q and %q have different hash tags (CROSSSLOT in cluster mode)", out[0], k)
		}
	}
	return out, nil
}

// hashTag returns what Redis Cluster hashes: the text between the first "{"
// and the next "}", if non-empty.
func hashTag(key string) string {
	open := strings.IndexByte(key, '{')
	if open < 0 {
		return ""
	}
	end := strings.IndexByte(key[open+1:], '}')
	if end <= 0 {
		return ""
	}
	return key[open+1 : open+1+end]
}

// newToken returns 128 random bits, hex-encoded. The token stops one holder
// from releasing another holder's keys.
func newToken() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never fails (Go 1.24+); it crashes instead
	return hex.EncodeToString(b[:])
}
