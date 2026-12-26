package booking

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/notify"
	"github.com/zeayush/hotel-reservation-go/internal/platform/logging"
)

// Job batch sizes: one run does at most this much, and the next run continues.
const (
	expireBatch = 100
	refundBatch = 50
)

// archiveBatch is how many reservations one archive statement moves; a run
// repeats it until none are left.
const archiveBatch = 500

// ExpireHolds is the expiry job (§6.5, N1): every PENDING reservation unpaid
// past hold_expires_at + HOLD_GRACE becomes CANCELED (payment_timeout) and its
// rooms are released. One reservation per transaction, claimed with SKIP
// LOCKED, so a payment in progress or a second API process is never waited
// on. It returns how many it expired.
func (s *Service) ExpireHolds(ctx context.Context) (int, error) {
	before := s.clock.Now().Add(-s.cfg.HoldGrace)
	n := 0
	for n < expireBatch {
		r, err := s.expireOne(ctx, before)
		if errors.Is(err, errNoChange) {
			return n, nil // nothing left to claim
		}
		if err != nil {
			return n, err
		}
		n++
		s.log.InfoContext(ctx, "unpaid hold expired",
			slog.String(logging.KeyReservationID, r.ID.String()), slog.Time("hold_expires_at", r.HoldExpiresAt))
		s.released(ctx, r)
	}
	return n, nil
}

// expireOne expires the oldest claimable hold that ended before before.
// errNoChange means there is none.
func (s *Service) expireOne(ctx context.Context, before time.Time) (domain.Reservation, error) {
	var got domain.Reservation
	err := s.store.WithTx(ctx, func(tx Tx) error {
		r, ok, err := tx.ClaimExpired(ctx, before)
		if err != nil {
			return err
		}
		if !ok {
			return errNoChange
		}
		c, ok, err := tx.Cancel(ctx, r.ID, domain.StatusPending, domain.CancelPaymentTimeout, nil)
		if err != nil {
			return err
		}
		if !ok {
			// We hold the row lock and it was PENDING: unreachable.
			return fmt.Errorf("expire %s: claimed but not cancelled", r.ID)
		}
		got = c
		if err := releaseTx(ctx, tx, c); err != nil {
			return err
		}
		if err := s.queue(ctx, tx, c, uuid.Nil, domain.KindHoldExpired, s.clock.Now(), notify.HoldExpired(c)); err != nil {
			return err
		}
		return endOffer(ctx, tx, c, domain.WaitlistExpired) // the chain moves on (§6.6)
	})
	if err != nil && !errors.Is(err, errNoChange) {
		return domain.Reservation{}, fmt.Errorf("expire holds: %w", err)
	}
	return got, err
}

// RetryRefunds is the refunds job (N5): it claims the owed refunds that are
// due, each with its next try already scheduled, and asks the provider again
// with the same idempotency key. It returns how many landed.
func (s *Service) RetryRefunds(ctx context.Context) (int, error) {
	due, err := s.store.ClaimDueRefunds(ctx, s.clock.Now(), refundBatch)
	if err != nil {
		return 0, fmt.Errorf("retry refunds: %w", err)
	}
	n := 0
	for _, r := range due {
		res, err := s.settleRefund(ctx, r)
		if err != nil {
			return n, fmt.Errorf("retry refunds: %w", err)
		}
		if !res.RefundPending {
			n++
		}
	}
	return n, nil
}
