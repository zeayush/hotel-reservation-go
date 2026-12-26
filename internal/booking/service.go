// Package booking is the Reservation service (§5, §6): holding inventory
// without ever double-booking it. Three guards protect every hold:
//
//  1. a Redis lock over the stay's slot keys (internal/lock, F11), which turns
//     contention away before it reaches Postgres;
//  2. a conditional UPDATE that matches only the row versions it read (F12);
//  3. the reserved_bounds CHECK constraint (F13).
//
// The lock can be lost (its TTL runs out under a slow holder, Redis fails
// over) and the code assumes it will be; the version check and the constraint
// are the guarantee.
//
// Global lock order, which every path follows (§5.3): Redis slot locks (by
// date) → reservation row → inventory rows (by date) → waitlist entry row.
// Breaking it deadlocks Redis against Postgres.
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
	"github.com/zeayush/hotel-reservation-go/internal/payment"
	"github.com/zeayush/hotel-reservation-go/internal/platform/clock"
	"github.com/zeayush/hotel-reservation-go/internal/platform/ids"
	"github.com/zeayush/hotel-reservation-go/internal/platform/logging"
)

// Config is booking's part of §11.
type Config struct {
	LockTTL              time.Duration // LOCK_TTL
	LockWait             time.Duration // LOCK_WAIT
	HoldTTL              time.Duration // HOLD_TTL
	HoldGrace            time.Duration // HOLD_GRACE: how long past its hold an unpaid reservation survives
	OptimisticMaxRetries int           // OPTIMISTIC_MAX_RETRIES
	ArchiveAfter         time.Duration // ARCHIVE_AFTER: how long after the stay a finished reservation is archived

	PublicURL           string        // PUBLIC_URL: base of the pay and offer links
	CheckinReminderLead time.Duration // CHECKIN_REMINDER_LEAD
	HoldReminderLead    time.Duration // HOLD_REMINDER_LEAD
}

// DefaultConfig returns §11's defaults.
func DefaultConfig() Config {
	return Config{
		LockTTL:              lock.DefaultTTL,
		LockWait:             lock.DefaultWait,
		HoldTTL:              10 * time.Minute,
		HoldGrace:            time.Minute,
		OptimisticMaxRetries: 5,
		ArchiveAfter:         365 * 24 * time.Hour,
		PublicURL:            "http://localhost:8081",
		CheckinReminderLead:  24 * time.Hour,
		HoldReminderLead:     2 * time.Minute,
	}
}

// ReleaseFunc is told, after the commit, that r's rooms were given back
// (cancel, reject, expire). main wires it to the waitlist promoter (§6.6);
// booking can't import waitlist, which places holds through booking.
type ReleaseFunc func(ctx context.Context, r domain.Reservation)

// optimisticBackoff is the first optimistic retry's jitter ceiling; it doubles
// per attempt: 10, 20, 40, 80, 160ms.
const optimisticBackoff = 10 * time.Millisecond

// currency is the only one supported.
const currency = "INR"

// ListLimit caps GET /v1/reservations; a sharded list merges to it too.
const ListLimit = 50

// Deps are the Service's collaborators. Store, Locker, Payments and Policies
// are required.
type Deps struct {
	Store     Store
	Locker    lock.Locker
	Payments  payment.Provider
	Policies  Policies
	Clock     clock.Clock  // default clock.Real
	IDs       ids.Gen      // default ids.V7
	Config    Config       // zero fields are not defaulted: use DefaultConfig
	Log       *slog.Logger // default discards
	OnRelease ReleaseFunc  // optional: runs after every commit that freed rooms
}

// Service books rooms.
type Service struct {
	store     Store
	locker    lock.Locker
	payments  payment.Provider
	policies  Policies
	clock     clock.Clock
	ids       ids.Gen
	cfg       Config
	log       *slog.Logger
	onRelease ReleaseFunc
}

// New returns a Service. It panics on a missing dependency, or a config that
// can't work: those are wiring bugs.
func New(d Deps) *Service {
	switch {
	case d.Store == nil || d.Locker == nil || d.Payments == nil || d.Policies == nil:
		panic("booking.New: missing dependency")
	case d.Config.LockTTL <= 0 || d.Config.HoldTTL <= 0 || d.Config.HoldGrace < 0 || d.Config.OptimisticMaxRetries < 1 ||
		d.Config.ArchiveAfter <= 0:
		panic("booking.New: invalid config; start from DefaultConfig")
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
		store: d.Store, locker: d.Locker, payments: d.Payments, policies: d.Policies,
		clock: d.Clock, ids: d.IDs, cfg: d.Config, log: d.Log, onRelease: d.OnRelease,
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
	return s.store.ReservationsForGuest(ctx, guestID, ListLimit)
}

// release frees the lease even if ctx is done. A lease that had expired is
// only logged: the version check covered the gap. Release is idempotent, so a
// deferred call after an explicit one is harmless.
func (s *Service) release(ctx context.Context, lease lock.Lease) {
	err := lock.ReleaseDetached(ctx, lease)
	switch {
	case err == nil:
	case errors.Is(err, lock.ErrLockLost):
		s.log.WarnContext(ctx, "lease expired before release; the version check still held",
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
