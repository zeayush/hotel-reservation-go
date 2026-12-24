package booking

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/lock"
	"github.com/zeayush/hotel-reservation-go/internal/platform/logging"
)

var (
	// errVersionConflict: the conditional update matched fewer nights than
	// were read. The transaction was rolled back; the caller retries.
	errVersionConflict = errors.New("booking: version conflict")
	// errReplay: the reservation insert found the key already used (N2). The
	// transaction was rolled back; the caller replays the stored reservation.
	// It is a normal outcome, not a failure.
	errReplay = errors.New("booking: idempotency key already used")
)

// HoldResult is a hold. Replayed reports that the key had already been used
// with the same request: the reservation is the original, in its current
// state (HTTP 200 + Idempotent-Replayed).
type HoldResult struct {
	Reservation domain.Reservation
	Replayed    bool
}

// Hold places a PENDING reservation (§6.1):
//
//  1. validate (today in the hotel's timezone); load the room type and hotel
//  2. price the stay from the nightly rates (F7)
//  3. the key is already used → replay, or IDEMPOTENCY_MISMATCH
//  4. lock the stay's slot keys
//     unavailable → the optimistic path; contention → replay check, then SLOT_BUSY
//  5. one transaction: insert the reservation FIRST (N2) → read the slots →
//     conditional update; a version conflict under the lock → release it
//     and go optimistic
//  6. release the lock, before any third-party call
//  7. create the provider order (order.go); a failure still returns the
//     hold, and POST …/payment-order retries it
func (s *Service) Hold(ctx context.Context, req HoldRequest) (HoldResult, error) {
	res, err := s.hold(ctx, req)
	if err != nil {
		return HoldResult{}, err
	}
	// lockedHold has returned, so its lease is released: never hold a lock
	// across a third-party call (§16.6). A replay gets its order too, if the
	// original's order creation failed.
	res.Reservation = s.ensureOrder(ctx, res.Reservation)
	return res, nil
}

// hold is steps 1-6 of Hold.
func (s *Service) hold(ctx context.Context, req HoldRequest) (HoldResult, error) {
	req = req.normalized()
	if req.RoomTypeID <= 0 {
		return HoldResult{}, domain.Invalid("room_type_id", "must be a positive integer")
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
	nightly, err := s.store.NightlyPrices(ctx, rt.ID, req.CheckIn, req.CheckOut)
	if err != nil {
		return HoldResult{}, fmt.Errorf("hold: price: %w", err)
	}
	if n := req.CheckIn.DaysUntil(req.CheckOut); len(nightly) != n {
		return HoldResult{}, fmt.Errorf("hold: priced %d of %d nights of room type %d", len(nightly), n, rt.ID)
	}
	r := s.newReservation(req, rt, domain.StayPrice(nightly, req.Rooms))
	ttl := s.holdTTL(req)

	// Step 3: the cheap check. Not the guarantee: a duplicate whose original
	// hasn't committed passes it, and the insert in holdTx catches it (N2).
	if res, ok, err := s.replay(ctx, r); ok || err != nil {
		return res, err
	}
	return s.lockedHold(ctx, r, ttl, hotel.Name)
}

// lockedHold is steps 4-6 of Hold.
func (s *Service) lockedHold(ctx context.Context, r domain.Reservation, ttl time.Duration, hotelName string) (HoldResult, error) {
	lease, err := s.locker.AcquireAll(ctx, lock.Keys(r.RoomTypeID, r.Nights()),
		lock.AcquireOptions{TTL: s.cfg.LockTTL, Wait: s.cfg.LockWait})
	switch {
	case errors.Is(err, lock.ErrUnavailable):
		s.log.WarnContext(ctx, "lock backend unavailable; optimistic fallback", logging.Err(err))
		return s.optimisticHold(ctx, r, ttl, hotelName)
	case errors.Is(err, lock.ErrNotAcquired):
		// A duplicate of a slow original waits on the original's lock. If the
		// original has committed by now, replay it rather than answer 409.
		if res, ok, err := s.replay(ctx, r); ok || err != nil {
			return res, err
		}
		return HoldResult{}, fmt.Errorf("hold room type %d: %w", r.RoomTypeID, domain.ErrSlotBusy)
	case err != nil:
		return HoldResult{}, fmt.Errorf("hold: acquire slot locks: %w", err)
	}
	defer s.release(ctx, lease)

	res, err := s.holdTx(ctx, r, ttl, hotelName)
	if errors.Is(err, errVersionConflict) {
		// Under the lock, a conflict means another writer changed a slot
		// without it: an admin resize, a release, or a holder whose lock had
		// expired (or ours had). The version check refused the stale write;
		// retry without the lock.
		s.log.InfoContext(ctx, "version conflict under the slot lock; retrying optimistically",
			slog.String(logging.KeyReservationID, r.ID.String()), logging.Token(lease.Token()))
		s.release(ctx, lease) // don't hold the lock through the retries
		return s.optimisticHold(ctx, r, ttl, hotelName)
	}
	return res, err
}

// optimisticHold is the hold without the lock: the transaction in a retry
// loop with full-jitter backoff (F12). Used when Redis is down, and after a
// version conflict under the lock.
func (s *Service) optimisticHold(ctx context.Context, r domain.Reservation, ttl time.Duration, hotelName string) (HoldResult, error) {
	for attempt := range s.cfg.OptimisticMaxRetries {
		res, err := s.holdTx(ctx, r, ttl, hotelName)
		if !errors.Is(err, errVersionConflict) {
			return res, err
		}
		if err := sleepJitter(ctx, optimisticBackoff<<attempt); err != nil {
			return HoldResult{}, fmt.Errorf("hold %s: %w", r.ID, err)
		}
	}
	return HoldResult{}, fmt.Errorf("hold %s: %d version conflicts: %w", r.ID, s.cfg.OptimisticMaxRetries, domain.ErrSlotBusy)
}

// holdTx is one attempt, in one transaction, in the global lock order:
// reservation row, then inventory rows, then the waitlist entry row.
func (s *Service) holdTx(ctx context.Context, r domain.Reservation, ttl time.Duration, hotelName string) (HoldResult, error) {
	nights := r.Nights()
	var stored domain.Reservation
	err := s.store.WithTx(ctx, func(tx Tx) error {
		// N2: the first write. A concurrent duplicate blocks here until its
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
			if sl.Available() < r.Rooms { // capacity, overbooking included (F6)
				return fmt.Errorf("no availability for %s: %w", sl.Date, domain.ErrSoldOut)
			}
			dates[i], versions[i] = sl.Date, sl.Version
		}

		n, err := tx.ReserveSlots(ctx, r.RoomTypeID, dates, versions, r.Rooms)
		if err != nil {
			return err
		}
		if n != int64(len(nights)) {
			return errVersionConflict // RowsAffected is the only signal
		}

		if r.Source == domain.SourceWaitlist {
			// N6: the offer and its hold commit together, or neither does.
			ok, err := tx.MarkOffered(ctx, r.WaitlistEntryID, got.ID)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("entry %s: %w", r.WaitlistEntryID, domain.ErrWaitlistEntryNotWaiting)
			}
		}
		stored = got
		return s.queueHeld(ctx, tx, got, hotelName)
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

func (s *Service) newReservation(req HoldRequest, rt domain.RoomType, amount int64) domain.Reservation {
	return domain.Reservation{
		ID:              s.ids.New(),
		HotelID:         rt.HotelID,
		RoomTypeID:      rt.ID,
		CheckIn:         req.CheckIn,
		CheckOut:        req.CheckOut,
		Rooms:           req.Rooms,
		GuestID:         req.GuestID,
		Guest:           req.Guest,
		Status:          domain.StatusPending,
		AmountPaise:     amount,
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
