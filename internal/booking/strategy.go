package booking

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

// Strategy is how Hold protects inventory (BOOKING_STRATEGY, PLAN.md §5).
type Strategy string

// Strategies.
const (
	// StrategyLock is the default: Redis lease, then the conditional update;
	// optimistic fallback when Redis is unavailable.
	StrategyLock Strategy = "lock"
	// StrategyOptimistic is version-checked retries only: the benchmark
	// baseline, and what lock falls back to.
	StrategyOptimistic Strategy = "optimistic"
	// StrategyNaive is broken on purpose, for the demo: read, sleep, write the
	// stale value back. Config refuses it unless dev endpoints are on.
	StrategyNaive Strategy = "naive"
)

// ParseStrategy returns the Strategy named s.
func ParseStrategy(s string) (Strategy, error) {
	switch st := Strategy(s); st {
	case StrategyLock, StrategyOptimistic, StrategyNaive:
		return st, nil
	}
	return "", fmt.Errorf("unknown booking strategy %q (want lock, optimistic or naive)", s)
}

// naiveHold reproduces the lost update (PLAN.md §5): it reads total_reserved,
// sleeps NaiveDelay to widen the race window, and writes back the stale value
// plus its rooms, with no version check and no bound. Two holds that read the
// same value both "succeed", total_reserved counts one of them, and only the
// invariant check notices: each write on its own satisfies the CHECK
// constraint. Never the default; never in production.
func (s *Service) naiveHold(ctx context.Context, r domain.Reservation, ttl time.Duration) (HoldResult, error) {
	nights := r.Nights()
	var stored domain.Reservation
	err := s.store.WithTx(ctx, func(tx Tx) error {
		slots, err := tx.ReadSlots(ctx, r.RoomTypeID, r.CheckIn, r.CheckOut)
		if err != nil {
			return err
		}
		if len(slots) != len(nights) {
			return fmt.Errorf("room type %d: %w", r.RoomTypeID, domain.ErrNotBookable)
		}
		dates, values := make([]domain.Date, len(slots)), make([]int64, len(slots))
		for i, sl := range slots {
			if sl.Available() < r.Rooms {
				return fmt.Errorf("no availability for %s: %w", sl.Date, domain.ErrSoldOut)
			}
			dates[i], values[i] = sl.Date, int64(sl.TotalReserved+r.Rooms)
		}

		if err := sleepCtx(ctx, s.cfg.NaiveDelay); err != nil {
			return err
		}
		if err := tx.NaiveReserve(ctx, r.RoomTypeID, dates, values); err != nil {
			return err
		}
		got, inserted, err := tx.InsertReservation(ctx, r, ttl)
		if err != nil {
			return err
		}
		if !inserted {
			return errReplay
		}
		stored = got
		return nil
	})
	switch {
	case errors.Is(err, errReplay):
		res, ok, err := s.replay(ctx, r)
		if err != nil || !ok {
			return HoldResult{}, fmt.Errorf("hold %s: replay: %w", r.ID, errors.Join(err, domain.ErrSlotBusy))
		}
		return res, nil
	case err != nil:
		return HoldResult{}, fmt.Errorf("hold %s: %w", r.ID, err)
	}
	return HoldResult{Reservation: stored}, nil
}

// sleepCtx sleeps d, or until ctx ends.
func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
