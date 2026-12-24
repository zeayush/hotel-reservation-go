package booking

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/lock"
	"github.com/zeayush/hotel-reservation-go/internal/platform/logging"
)

var (
	// errVersionConflict: the conditional update matched fewer nights than
	// were read. The transaction was rolled back; the caller retries.
	errVersionConflict = errors.New("booking: version conflict")
	// errReplay: the reservation insert found the key already used (A1). The
	// transaction was rolled back; the caller replays the stored reservation.
	// It is a normal outcome, not a failure.
	errReplay = errors.New("booking: idempotency key already used")
)

// HoldResult is a hold. Replayed reports that the key had already been used
// with the same request: the reservation is the original, in its current
// state (HTTP 200 + Idempotent-Replayed, A1's replay contract).
type HoldResult struct {
	Reservation domain.Reservation
	Replayed    bool
}

// Hold places a PENDING_PAYMENT hold (PLAN.md §5 with A1's order):
//
//  1. validate (today in the hotel's timezone); load the room type
//  2. fast path: the key is already used → replay or IDEMPOTENCY_MISMATCH
//     then by Config.Strategy (strategy.go): lock (below), optimistic (steps
//     4-5 without a lease), or naive (broken on purpose)
//  3. lease the stay's slot keys
//     unavailable → optimistic path; contention → replay check, then SLOT_BUSY
//  4. one transaction, under the A2 deadline guard:
//     insert the reservation FIRST (A1) → read slots → conditional update
//  5. version conflict on the lock path → A3 accounting, release, optimistic
//  6. release the lease, before any third-party call
//
// TODO(booking/hold.go + payment, Day 4): step 9, CreateOrder after release,
// recorded in payment_orders (A6); a failure still returns the hold.
func (s *Service) Hold(ctx context.Context, req HoldRequest) (res HoldResult, err error) {
	defer func() { s.m.hold(string(s.cfg.Strategy), outcomeOf(res, err)) }()

	req = req.normalized()
	if req.RoomTypeID <= 0 {
		return HoldResult{}, domain.Invalid("room_type_id", "must be a positive integer")
	}
	if req.WaitlistEntryID != uuid.Nil {
		// TODO(store/postgres/waitlist.go, Day 6): MarkOffered in holdTx (A9).
		// Until then a waitlist hold would commit without its offer.
		return HoldResult{}, errors.New("booking: waitlist holds are not supported yet")
	}
	rt, hotel, err := s.store.RoomType(ctx, req.RoomTypeID)
	if err != nil {
		return HoldResult{}, fmt.Errorf("hold: room type %d: %w", req.RoomTypeID, err)
	}
	loc, err := hotel.Location()
	if err != nil {
		return HoldResult{}, fmt.Errorf("hold: hotel %d timezone: %w", hotel.ID, err)
	}
	if err := req.Validate(domain.DateOf(s.clock.Now(), loc)); err != nil {
		return HoldResult{}, err
	}
	r := s.newReservation(req, rt)
	ttl := s.holdTTL(req)

	// Step 2: the cheap check. Not the guarantee: a duplicate whose original
	// hasn't committed passes it, and the insert in holdTx catches it (A1).
	if res, ok, err := s.replay(ctx, r); ok || err != nil {
		return res, err
	}

	switch s.cfg.Strategy {
	case StrategyOptimistic:
		return s.optimisticHold(ctx, r, ttl)
	case StrategyNaive:
		return s.naiveHold(ctx, r, ttl)
	case StrategyLock:
	}
	return s.lockedHold(ctx, r, ttl)
}

// lockedHold is steps 3-6 of Hold: the default strategy.
func (s *Service) lockedHold(ctx context.Context, r domain.Reservation, ttl time.Duration) (res HoldResult, err error) {
	lease, err := s.locker.AcquireAll(ctx, lock.Keys(r.RoomTypeID, r.Nights()),
		lock.AcquireOptions{TTL: s.cfg.LockTTL, Wait: s.cfg.LockWait})
	switch {
	case errors.Is(err, lock.ErrUnavailable):
		s.m.fallback()
		s.log.WarnContext(ctx, "lock backend unavailable; optimistic fallback",
			slog.String(logging.KeyStrategy, string(s.cfg.Strategy)), logging.Err(err))
		return s.optimisticHold(ctx, r, ttl)
	case errors.Is(err, lock.ErrNotAcquired):
		// A duplicate of a slow original waits on the original's lease. If the
		// original has committed by now, replay it rather than answer 409.
		if res, ok, err := s.replay(ctx, r); ok || err != nil {
			return res, err
		}
		return HoldResult{}, fmt.Errorf("hold room type %d: %w", r.RoomTypeID, domain.ErrSlotBusy)
	case err != nil:
		return HoldResult{}, fmt.Errorf("hold: acquire slot locks: %w", err)
	}
	defer s.release(ctx, lease)

	res, err = s.holdUnderLease(ctx, lease, r, ttl)
	if errors.Is(err, errVersionConflict) {
		s.onLockPathConflict(ctx, lease)
		s.release(ctx, lease) // don't hold the lease through the retries
		return s.optimisticHold(ctx, r, ttl)
	}
	return res, err
}

// holdUnderLease runs the hold transaction under the A2 guard and reports a
// guard hit as SLOT_BUSY: the client's retry either books or gets SOLD_OUT.
func (s *Service) holdUnderLease(ctx context.Context, lease lock.Lease, r domain.Reservation, ttl time.Duration) (HoldResult, error) {
	txCtx, cancel := s.txContext(ctx, lease)
	defer cancel()
	res, err := s.holdTx(txCtx, r, ttl)
	if err != nil && ctx.Err() == nil && errors.Is(txCtx.Err(), context.DeadlineExceeded) {
		s.m.txDeadline()
		s.log.WarnContext(ctx, "hold transaction reached the lease deadline; rolled back before it could write unguarded",
			slog.String(logging.KeyReservationID, r.ID.String()), logging.Token(lease.Token()))
		return HoldResult{}, fmt.Errorf("hold %s: lease about to expire: %w", r.ID, domain.ErrSlotBusy)
	}
	return res, err
}

// onLockPathConflict is A3: a version conflict while holding the lease is not
// proof the lease was lost. Other writers bump versions without the lock (an
// admin PATCH, a replica booking optimistically, the reaper with Redis down).
func (s *Service) onLockPathConflict(ctx context.Context, lease lock.Lease) {
	held, err := lease.Held(ctx)
	switch {
	case err != nil:
		s.log.WarnContext(ctx, "version conflict on the lock path; lease state unknown",
			logging.Token(lease.Token()), logging.Err(err))
	case held:
		s.m.versionConflict(pathLock)
	default:
		// lease.Held counted lock_lost_total (once per lease).
		s.log.WarnContext(ctx, "version conflict on the lock path: lease lost mid-transaction; layer 2 caught it",
			logging.Token(lease.Token()))
	}
}

// optimisticHold is the hold without the lease: the transaction in a retry
// loop with full-jitter backoff (PLAN.md §5). Used when the lock backend is
// down, and once after a lock-path conflict.
func (s *Service) optimisticHold(ctx context.Context, r domain.Reservation, ttl time.Duration) (HoldResult, error) {
	for attempt := range s.cfg.OptimisticMaxRetries {
		res, err := s.holdTx(ctx, r, ttl)
		if !errors.Is(err, errVersionConflict) {
			return res, err
		}
		s.m.versionConflict(pathOptimistic)
		if err := sleepJitter(ctx, optimisticBackoff<<attempt); err != nil {
			return HoldResult{}, fmt.Errorf("hold %s: %w", r.ID, err)
		}
	}
	return HoldResult{}, fmt.Errorf("hold %s: %d version conflicts: %w", r.ID, s.cfg.OptimisticMaxRetries, domain.ErrSlotBusy)
}

// holdTx is one attempt, in one transaction, in the global lock order:
// reservation row, then inventory rows.
func (s *Service) holdTx(ctx context.Context, r domain.Reservation, ttl time.Duration) (HoldResult, error) {
	nights := r.Nights()
	var stored domain.Reservation
	err := s.store.WithTx(ctx, func(tx Tx) error {
		// A1: the first write. A concurrent duplicate blocks here until its
		// original ends; if the original committed, we replay it and the
		// inventory check never runs for the duplicate.
		got, inserted, err := tx.InsertReservation(ctx, r, ttl)
		if err != nil {
			return err
		}
		if !inserted {
			return errReplay
		}

		slots, err := tx.ReadSlots(ctx, r.RoomTypeID, r.CheckIn, r.CheckOut)
		if err != nil {
			return err
		}
		if len(slots) != len(nights) {
			return fmt.Errorf("room type %d has %d of %d nights from %s: %w",
				r.RoomTypeID, len(slots), len(nights), r.CheckIn, domain.ErrNotBookable)
		}
		dates, versions := make([]domain.Date, len(slots)), make([]int64, len(slots))
		for i, sl := range slots {
			if sl.Available() < r.Rooms {
				return fmt.Errorf("no availability for %s: %w", sl.Date, domain.ErrSoldOut)
			}
			dates[i], versions[i] = sl.Date, sl.Version
		}

		// A2: the chaos hook sits exactly here, between the read and the
		// conditional update, so a stalled holder reaches the update with
		// the versions it read before its lease expired.
		s.pauseAfterRead(ctx)

		n, err := tx.ReserveSlots(ctx, r.RoomTypeID, dates, versions, r.Rooms)
		if err != nil {
			return err
		}
		if n != int64(len(nights)) {
			return errVersionConflict // RowsAffected is the only signal
		}

		// TODO(store/postgres/outbox.go, Day 5): outbox reservation.held {source}.
		// TODO(store/postgres/notifications.go, Day 6): enqueue hold_expiring at
		// hold_expires_at - lead, payload frozen (A10).
		stored = got
		return nil
	})
	switch {
	case errors.Is(err, errReplay):
		res, ok, err := s.replay(ctx, r)
		if err != nil {
			return HoldResult{}, err
		}
		if !ok {
			// The insert saw a committed row that we now can't read. Not
			// possible under READ COMMITTED short of a deletion; let the
			// client retry.
			return HoldResult{}, fmt.Errorf("hold %s: key in use but no row: %w", r.ID, domain.ErrSlotBusy)
		}
		return res, nil
	case err != nil:
		return HoldResult{}, fmt.Errorf("hold %s: %w", r.ID, err)
	}
	return HoldResult{Reservation: stored}, nil
}

// replay looks up the guest's reservation for r's key. ok is true for a replay
// of the same request; a different request under the key is
// domain.ErrIdempotencyMismatch; no reservation is (false, nil).
func (s *Service) replay(ctx context.Context, r domain.Reservation) (HoldResult, bool, error) {
	existing, err := s.store.ReservationByKey(ctx, r.GuestID, r.IdempotencyKey)
	switch {
	case errors.Is(err, domain.ErrNotFound):
		return HoldResult{}, false, nil
	case err != nil:
		return HoldResult{}, false, fmt.Errorf("idempotency check: %w", err)
	}
	if !bytes.Equal(existing.RequestHash, r.RequestHash) {
		return HoldResult{}, false, fmt.Errorf("reservation %s: %w", existing.ID, domain.ErrIdempotencyMismatch)
	}
	return HoldResult{Reservation: existing, Replayed: true}, true, nil
}

func (s *Service) newReservation(req HoldRequest, rt domain.RoomType) domain.Reservation {
	return domain.Reservation{
		ID:              s.ids.New(),
		RoomTypeID:      rt.ID,
		CheckIn:         req.CheckIn,
		CheckOut:        req.CheckOut,
		Rooms:           req.Rooms,
		GuestID:         req.GuestID,
		Guest:           req.Guest,
		Status:          domain.StatusPendingPayment,
		AmountPaise:     domain.StayPrice(rt.PricePaise, req.CheckIn.DaysUntil(req.CheckOut), req.Rooms),
		Currency:        currency,
		IdempotencyKey:  req.IdempotencyKey,
		RequestHash:     req.Hash(),
		Source:          req.Source,
		WaitlistEntryID: req.WaitlistEntryID,
	}
}

func (s *Service) holdTTL(req HoldRequest) time.Duration {
	if req.HoldTTL > 0 {
		return req.HoldTTL
	}
	return s.cfg.HoldTTL
}

func outcomeOf(res HoldResult, err error) string {
	var ve *domain.ValidationError
	switch {
	case err == nil && res.Replayed:
		return outcomeReplayed
	case err == nil:
		return outcomeCreated
	case errors.Is(err, domain.ErrSoldOut):
		return outcomeSoldOut
	case errors.Is(err, domain.ErrNotBookable):
		return outcomeNotBookable
	case errors.Is(err, domain.ErrSlotBusy):
		return outcomeSlotBusy
	case errors.Is(err, domain.ErrIdempotencyMismatch):
		return outcomeMismatch
	case errors.As(err, &ve):
		return outcomeInvalid
	}
	return outcomeError
}
