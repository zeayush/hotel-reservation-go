// Package booking is the critical section (PLAN.md §5): holding inventory
// without ever double-booking it. Three layers guard every hold:
//
//  1. a Redis lease over the stay's slot keys (internal/lock), which sheds
//     contention before it reaches Postgres;
//  2. a conditional UPDATE that matches only the row versions it read;
//  3. the reserved_bounds CHECK constraint.
//
// Layer 1 can be lost (a GC pause, a Redis failover) and the code assumes it
// will be; layers 2 and 3 are the guarantee.
//
// Global lock order, which every path follows (Conventions §6): Redis slot
// locks (by date) → reservation row → inventory rows (by date) → waitlist entry
// row → refund row. Breaking it deadlocks Redis against Postgres.
package booking

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"time"

	"github.com/google/uuid"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/lock"
	"github.com/zeayush/hotel-reservation-go/internal/platform/clock"
	"github.com/zeayush/hotel-reservation-go/internal/platform/ids"
	"github.com/zeayush/hotel-reservation-go/internal/platform/logging"
)

// Config is booking's part of PLAN.md §12.
type Config struct {
	Strategy   Strategy      // BOOKING_STRATEGY
	NaiveDelay time.Duration // NAIVE_DELAY: the naive strategy's race window
	// Chaos honours WithChaosPause (ENABLE_DEV_ENDPOINTS, A2).
	Chaos bool

	LockTTL  time.Duration // LOCK_TTL
	LockWait time.Duration // LOCK_WAIT
	// LockTxGuard gives the hold transaction a deadline of the lease's
	// deadline minus txGuardMargin, so the lease can't expire while the
	// transaction still writes (LOCK_TX_GUARD, A2).
	LockTxGuard          bool
	HoldTTL              time.Duration // HOLD_TTL
	OptimisticMaxRetries int           // OPTIMISTIC_MAX_RETRIES
}

// DefaultConfig returns PLAN.md §12's defaults.
func DefaultConfig() Config {
	return Config{
		Strategy:             StrategyLock,
		NaiveDelay:           50 * time.Millisecond,
		LockTTL:              lock.DefaultTTL,
		LockWait:             lock.DefaultWait,
		LockTxGuard:          true,
		HoldTTL:              10 * time.Minute,
		OptimisticMaxRetries: 5,
	}
}

// txGuardMargin is subtracted from the lease deadline. A whole second, not a
// few milliseconds, because Lease.Deadline over-estimates Redis's own expiry.
const txGuardMargin = time.Second

// optimisticBackoff is the first optimistic retry's jitter ceiling; it doubles
// per attempt: 10, 20, 40, 80, 160ms (PLAN.md §5).
const optimisticBackoff = 10 * time.Millisecond

// currency is the only one supported (README: limitations).
const currency = "INR"

// listLimit caps GET /v1/reservations.
const listLimit = 50

// Deps are the Service's collaborators. Store and Locker are required.
type Deps struct {
	Store   Store
	Locker  lock.Locker
	Clock   clock.Clock  // default clock.Real
	IDs     ids.Gen      // default ids.V7
	Config  Config       // zero fields are not defaulted: use DefaultConfig
	Metrics *Metrics     // may be nil
	Log     *slog.Logger // default discards
}

// Service books rooms.
type Service struct {
	store  Store
	locker lock.Locker
	clock  clock.Clock
	ids    ids.Gen
	cfg    Config
	m      *Metrics
	log    *slog.Logger
}

// New returns a Service. It panics on a missing Store or Locker, or a config
// that can't work: those are wiring bugs.
func New(d Deps) *Service {
	switch {
	case d.Store == nil || d.Locker == nil:
		panic("booking.New: missing dependency")
	case d.Config.LockTTL <= 0 || d.Config.HoldTTL <= 0 || d.Config.OptimisticMaxRetries < 1:
		panic("booking.New: invalid config; start from DefaultConfig")
	case d.Config.LockTxGuard && d.Config.LockTTL <= txGuardMargin:
		panic("booking.New: LockTxGuard needs LockTTL > 1s")
	}
	if _, err := ParseStrategy(string(d.Config.Strategy)); err != nil {
		panic("booking.New: " + err.Error())
	}
	if d.Clock == nil {
		d.Clock = clock.Real{}
	}
	if d.IDs == nil {
		d.IDs = ids.V7{}
	}
	if d.Log == nil {
		d.Log = slog.New(slog.DiscardHandler)
	}
	return &Service{
		store: d.Store, locker: d.Locker, clock: d.Clock, ids: d.IDs,
		cfg: d.Config, m: d.Metrics, log: d.Log,
	}
}

// Get returns one of the guest's reservations. Another guest's reservation is
// domain.ErrNotFound, not ErrForbidden: whether an ID exists is not the
// caller's business.
func (s *Service) Get(ctx context.Context, guestID string, id uuid.UUID) (domain.Reservation, error) {
	r, err := s.store.Reservation(ctx, id)
	if err != nil {
		return domain.Reservation{}, err
	}
	if r.GuestID != guestID {
		return domain.Reservation{}, domain.ErrNotFound
	}
	return r, nil
}

// List returns the guest's most recent reservations, newest first.
func (s *Service) List(ctx context.Context, guestID string) ([]domain.Reservation, error) {
	return s.store.ReservationsForGuest(ctx, guestID, listLimit)
}

// txContext is the A2 guard: with LockTxGuard, the transaction must finish
// txGuardMargin before the lease could expire, so a holder that stalled (a GC
// pause) fails on its next statement instead of writing under a lost lease.
func (s *Service) txContext(ctx context.Context, lease lock.Lease) (context.Context, context.CancelFunc) {
	if !s.cfg.LockTxGuard {
		return ctx, func() {}
	}
	return context.WithDeadline(ctx, lease.Deadline().Add(-txGuardMargin))
}

// release frees the lease even if ctx is done. A lease that had expired is
// counted as lost by the lock package (once per lease, A3); here it's only
// logged. Release is idempotent, so a deferred call after an explicit one is
// harmless.
func (s *Service) release(ctx context.Context, lease lock.Lease) {
	err := lock.ReleaseDetached(ctx, lease)
	switch {
	case err == nil:
	case errors.Is(err, lock.ErrLockLost):
		s.log.WarnContext(ctx, "lease expired before release; layer 2 still held",
			logging.Token(lease.Token()), logging.Err(err))
	default:
		s.log.WarnContext(ctx, "lease release failed; keys expire with their TTL",
			logging.Token(lease.Token()), logging.Err(err))
	}
}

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
