package booking

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/google/uuid"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/notify"
	"github.com/zeayush/hotel-reservation-go/internal/platform/logging"
	"github.com/zeayush/hotel-reservation-go/internal/refund"
)

// cancelAttempts bounds the re-read loop when a payment, an expiry or another
// cancel keeps moving the reservation under us.
const cancelAttempts = 3

// CancelResult is the reservation after a cancel. RefundPending is true when
// a refund is owed but the provider hasn't accepted it yet: the refunds job
// retries it (N5), and the API answers 202.
type CancelResult struct {
	Reservation   domain.Reservation
	RefundPending bool
}

// Cancel is DELETE /v1/reservations/{id} (§6.3), the guest's cancel. A PAID
// reservation is refunded what its room type's policy grants, and a policy
// can forbid the cancel (domain.ErrCancellationNotAllowed). Cancelling an
// ended reservation returns it as it is, and retries a refund still owed.
func (s *Service) Cancel(ctx context.Context, guestID string, id uuid.UUID) (CancelResult, error) {
	return s.cancel(ctx, id, func(r domain.Reservation) error {
		if r.GuestID != guestID {
			return domain.ErrNotFound
		}
		return nil
	}, domain.CancelGuest)
}

// StaffCancel is DELETE /v1/admin/reservations/{id} (F18): any guest's
// reservation, no policy, a full refund.
func (s *Service) StaffCancel(ctx context.Context, id uuid.UUID) (CancelResult, error) {
	return s.cancel(ctx, id, func(domain.Reservation) error { return nil }, domain.CancelStaff)
}

func (s *Service) cancel(ctx context.Context, id uuid.UUID, allowed func(domain.Reservation) error, reason string) (CancelResult, error) {
	for range cancelAttempts {
		r, err := s.store.Reservation(ctx, id)
		if err != nil {
			return CancelResult{}, err
		}
		if err := allowed(r); err != nil {
			return CancelResult{}, fmt.Errorf("reservation %s: %w", id, err)
		}

		var refundPaise *int64
		switch r.Status {
		case domain.StatusPending:
			// Unpaid: nothing to refund.
		case domain.StatusPaid:
			amount := r.AmountPaise
			if reason != domain.CancelStaff {
				if amount, err = s.refundFor(ctx, r); err != nil {
					return CancelResult{}, err
				}
			}
			refundPaise = &amount
		case domain.StatusCanceled, domain.StatusRejected, domain.StatusRefunded:
			if owed(r) {
				return s.settleRefund(ctx, r)
			}
			return CancelResult{Reservation: r}, nil
		default:
			return CancelResult{}, fmt.Errorf("reservation %s: unknown status %q", r.ID, r.Status)
		}

		got, err := s.cancelTx(ctx, r, reason, refundPaise)
		if errors.Is(err, errNoChange) {
			continue // paid, expired or canceled meanwhile: decide again
		}
		if err != nil {
			return CancelResult{}, err
		}
		s.released(ctx, got)
		if owed(got) {
			return s.settleRefund(ctx, got)
		}
		return CancelResult{Reservation: got}, nil
	}
	return CancelResult{}, fmt.Errorf("cancel %s: changed %d times while cancelling: %w", id, cancelAttempts, domain.ErrConflict)
}

// cancelTx moves r from its current status to CANCELED and releases its rooms,
// in one transaction (§6.3, §6.4).
func (s *Service) cancelTx(ctx context.Context, r domain.Reservation, reason string, refundPaise *int64) (domain.Reservation, error) {
	var got domain.Reservation
	err := s.store.WithTx(ctx, func(tx Tx) error {
		c, ok, err := tx.Cancel(ctx, r.ID, r.Status, reason, refundPaise)
		if err != nil {
			return err
		}
		if !ok {
			return errNoChange
		}
		got = c
		if err := releaseTx(ctx, tx, c); err != nil {
			return err
		}
		if err := s.queue(ctx, tx, c, uuid.Nil, domain.KindBookingCancelled, s.clock.Now(), notify.BookingCancelled(c)); err != nil {
			return err
		}
		return endOffer(ctx, tx, c, domain.WaitlistCanceled)
	})
	if err != nil && !errors.Is(err, errNoChange) {
		return domain.Reservation{}, fmt.Errorf("cancel %s: %w", r.ID, err)
	}
	return got, err
}

// refundFor asks the room type's policy what a guest cancelling r now gets
// back (F17). A veto is domain.ErrCancellationNotAllowed.
func (s *Service) refundFor(ctx context.Context, r domain.Reservation) (int64, error) {
	rt, hotel, err := s.store.RoomTypeIncludingDeleted(ctx, r.RoomTypeID)
	if err != nil {
		return 0, fmt.Errorf("cancel %s: room type %d: %w", r.ID, r.RoomTypeID, err)
	}
	loc, err := hotel.Location()
	if err != nil {
		return 0, fmt.Errorf("cancel %s: hotel %d timezone: %w", r.ID, hotel.ID, err)
	}
	policy, err := s.policies.Parse(rt.RefundPolicy)
	if err != nil {
		// The catalog validated it when it was saved: a stored policy that no
		// longer parses is a bug, not the guest's fault.
		return 0, fmt.Errorf("cancel %s: stored refund policy of room type %d: %v", r.ID, rt.ID, err) //nolint:errorlint // must not surface as a 400
	}
	d, err := policy.Evaluate(refund.Input{
		AmountPaise: r.AmountPaise,
		CheckinAt:   hotel.CheckinTime.At(r.CheckIn, loc),
		Now:         s.clock.Now(),
	})
	if err != nil {
		return 0, fmt.Errorf("cancel %s: %w", r.ID, err)
	}
	return min(max(d.RefundPaise, 0), r.AmountPaise), nil
}

// owed reports whether r has a refund the provider hasn't accepted yet.
func owed(r domain.Reservation) bool { return r.RefundPaise > 0 && r.RefundID == "" }

// settleRefund asks the provider for r's owed refund, with the reservation ID
// as the idempotency key, so every retry (this call, the job, another DELETE)
// is the same refund. On success r becomes REFUNDED. On failure it stays as it
// is with the refund owed, for the job to retry (N5); that is not an error to
// the caller.
func (s *Service) settleRefund(ctx context.Context, r domain.Reservation) (CancelResult, error) {
	refundID, err := s.payments.Refund(ctx, r.PaymentID, r.RefundPaise, r.ID.String())
	if err != nil {
		s.log.WarnContext(ctx, "refund failed; the refunds job will retry",
			slog.String(logging.KeyReservationID, r.ID.String()), slog.Int64("refund_paise", r.RefundPaise), logging.Err(err))
		return CancelResult{Reservation: r, RefundPending: true}, nil
	}
	var got domain.Reservation
	err = s.store.WithTx(ctx, func(tx Tx) error {
		ref, ok, err := tx.MarkRefunded(ctx, r.ID, refundID)
		if err != nil {
			return err
		}
		if !ok {
			return errNoChange // another attempt recorded the same refund
		}
		got = ref
		kind, p := domain.KindRefundProcessed, notify.RefundProcessed(ref)
		if ref.PaidAt.After(ref.CanceledAt) { // paid after it ended: a late payment (N4)
			kind, p = domain.KindLatePaymentRefunded, notify.LatePaymentRefunded(ref)
		}
		return s.queue(ctx, tx, ref, uuid.Nil, kind, s.clock.Now(), p)
	})
	switch {
	case errors.Is(err, errNoChange):
		cur, err := s.store.Reservation(ctx, r.ID)
		if err != nil {
			return CancelResult{}, fmt.Errorf("refund %s: %w", r.ID, err)
		}
		return CancelResult{Reservation: cur, RefundPending: owed(cur)}, nil
	case err != nil:
		// The provider has the refund; recording it failed. The job retries
		// with the same key, gets the same refund ID, and records it then.
		s.log.WarnContext(ctx, "refund accepted but not recorded; the refunds job will record it",
			slog.String(logging.KeyReservationID, r.ID.String()), logging.Err(err))
		return CancelResult{Reservation: r, RefundPending: true}, nil
	}
	return CancelResult{Reservation: got}, nil
}
