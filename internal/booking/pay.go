package booking

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/payment"
	"github.com/zeayush/hotel-reservation-go/internal/platform/logging"
)

// PayOutcome is what a payment did to the reservation.
type PayOutcome int

// Pay outcomes. httpapi maps each to a status.
const (
	// PayPaid: PENDING → PAID, or the same payment sent again. 200.
	PayPaid PayOutcome = iota
	// PayRejected: the payment failed; PENDING → REJECTED. 200.
	PayRejected
	// PayUnchanged: a failed payment for a reservation that is no longer
	// PENDING. Nothing changed. 200.
	PayUnchanged
	// PayInProgress: the provider hasn't settled the payment. 202; ask again.
	PayInProgress
	// PayLateRefunded: the payment was captured after the hold had lapsed. It
	// is refunded in full (N4), or owed if the refund call failed. 409.
	PayLateRefunded
)

// PayResult is the reservation after a payment, and what happened.
type PayResult struct {
	Reservation domain.Reservation
	Outcome     PayOutcome
}

// Pay is POST /v1/reservations/{id}/payment (§6.2). The payment is fetched
// from the provider, the source of truth: a client can't claim a payment that
// didn't happen, or one for another order or amount.
func (s *Service) Pay(ctx context.Context, guestID string, id uuid.UUID, paymentID string) (PayResult, error) {
	paymentID = strings.TrimSpace(paymentID)
	if paymentID == "" {
		return PayResult{}, domain.Invalid("payment_id", "is required")
	}
	r, err := s.Get(ctx, guestID, id)
	if err != nil {
		return PayResult{}, err
	}
	if r.PaymentID == paymentID {
		return s.alreadyRecorded(r), nil // the same payment again
	}

	p, err := s.payments.Payment(ctx, paymentID)
	switch {
	case errors.Is(err, payment.ErrUnknownPayment):
		return PayResult{}, domain.Invalid("payment_id", "unknown payment")
	case err != nil:
		return PayResult{}, fmt.Errorf("fetch payment %s: %w: %w", paymentID, domain.ErrUnavailable, err)
	}
	if r.PaymentOrderID == "" || p.OrderID != r.PaymentOrderID || p.AmountPaise != r.AmountPaise {
		return PayResult{}, domain.Invalid("payment_id", "not a payment of this reservation's order and amount")
	}

	switch p.Status {
	case payment.StatusCaptured:
		return s.captured(ctx, r, paymentID)
	case payment.StatusFailed:
		return s.failed(ctx, r)
	case payment.StatusCreated, payment.StatusAuthorized:
		return PayResult{Reservation: r, Outcome: PayInProgress}, nil
	}
	return PayResult{}, fmt.Errorf("payment %s: unknown status %q", paymentID, p.Status)
}

// alreadyRecorded answers a payment the reservation already holds: still
// PAID; a late payment (recorded after the reservation ended); or a payment
// that was accepted, after which the reservation was canceled.
func (s *Service) alreadyRecorded(r domain.Reservation) PayResult {
	switch {
	case r.Status == domain.StatusPaid:
		return PayResult{Reservation: r, Outcome: PayPaid}
	case r.PaidAt.After(r.CanceledAt):
		return PayResult{Reservation: r, Outcome: PayLateRefunded}
	}
	return PayResult{Reservation: r, Outcome: PayUnchanged}
}

// captured is PENDING → PAID; or, if the hold has lapsed, a late payment that
// is refunded in full (N4).
func (s *Service) captured(ctx context.Context, r domain.Reservation, paymentID string) (PayResult, error) {
	var (
		got  domain.Reservation
		late bool
	)
	err := s.store.WithTx(ctx, func(tx Tx) error {
		paid, ok, err := tx.MarkPaid(ctx, r.ID, paymentID)
		if err != nil || ok {
			// TODO(notify, Day 6): queue booking_confirmed now and
			// checkin_reminder at check-in − lead; a waitlist entry becomes
			// FULFILLED.
			got = paid
			return err
		}
		// No longer PENDING: expired, canceled or rejected while the guest
		// paid. Record the payment, so the refund is retried until it lands.
		rec, ok, err := tx.RecordLatePayment(ctx, r.ID, paymentID)
		if err != nil {
			return err
		}
		if !ok {
			return errNoChange
		}
		// TODO(notify, Day 6): queue late_payment_refunded.
		got, late = rec, true
		return nil
	})
	switch {
	case errors.Is(err, errNoChange):
		// A concurrent call recorded a payment first. Report what it did.
		cur, err := s.store.Reservation(ctx, r.ID)
		if err != nil {
			return PayResult{}, fmt.Errorf("pay %s: %w", r.ID, err)
		}
		if cur.PaymentID != paymentID {
			return PayResult{}, fmt.Errorf("reservation %s already has payment %s: %w", r.ID, cur.PaymentID, domain.ErrInvalidState)
		}
		return s.alreadyRecorded(cur), nil
	case err != nil:
		return PayResult{}, fmt.Errorf("pay %s: %w", r.ID, err)
	}
	if !late {
		return PayResult{Reservation: got, Outcome: PayPaid}, nil
	}
	s.log.WarnContext(ctx, "payment arrived after the hold lapsed; refunding in full",
		slog.String(logging.KeyReservationID, r.ID.String()), slog.String("status", string(got.Status)))
	// A failed refund is not the caller's error: it stays owed and the
	// refunds job retries it (N5).
	settled, err := s.settleRefund(ctx, got)
	if err != nil {
		return PayResult{}, fmt.Errorf("pay %s: %w", r.ID, err)
	}
	return PayResult{Reservation: settled.Reservation, Outcome: PayLateRefunded}, nil
}

// failed is PENDING → REJECTED, releasing the inventory (§6.2).
func (s *Service) failed(ctx context.Context, r domain.Reservation) (PayResult, error) {
	var got domain.Reservation
	err := s.store.WithTx(ctx, func(tx Tx) error {
		rej, ok, err := tx.Reject(ctx, r.ID)
		if err != nil {
			return err
		}
		if !ok {
			return errNoChange
		}
		got = rej
		return releaseTx(ctx, tx, rej)
	})
	switch {
	case errors.Is(err, errNoChange):
		cur, err := s.store.Reservation(ctx, r.ID)
		if err != nil {
			return PayResult{}, fmt.Errorf("reject %s: %w", r.ID, err)
		}
		return PayResult{Reservation: cur, Outcome: PayUnchanged}, nil
	case err != nil:
		return PayResult{}, fmt.Errorf("reject %s: %w", r.ID, err)
	}
	s.released(ctx, got)
	return PayResult{Reservation: got, Outcome: PayRejected}, nil
}
