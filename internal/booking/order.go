package booking

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/google/uuid"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/platform/logging"
)

// ensureOrder creates the provider order of an unpaid hold that has none
// (§6.1 step 7) and returns the reservation as stored. A failure is logged and
// the reservation returned without an order: the hold stands, and the client
// retries with POST …/payment-order.
func (s *Service) ensureOrder(ctx context.Context, r domain.Reservation) domain.Reservation {
	if r.Status != domain.StatusPending || r.PaymentOrderID != "" {
		return r
	}
	got, err := s.createOrder(ctx, r)
	if err != nil {
		s.log.WarnContext(ctx, "payment order not created; the client can retry",
			slog.String(logging.KeyReservationID, r.ID.String()), logging.Err(err))
		return r
	}
	return got
}

// CreatePaymentOrder is POST /v1/reservations/{id}/payment-order: it creates
// the provider order if the hold has none, and returns the reservation with
// it. Only a PENDING reservation can be paid; anything else is
// domain.ErrInvalidState.
func (s *Service) CreatePaymentOrder(ctx context.Context, guestID string, id uuid.UUID) (domain.Reservation, error) {
	r, err := s.Get(ctx, guestID, id)
	if err != nil {
		return domain.Reservation{}, err
	}
	switch {
	case r.Status != domain.StatusPending:
		return domain.Reservation{}, fmt.Errorf("reservation %s is %s: %w", r.ID, r.Status, domain.ErrInvalidState)
	case r.PaymentOrderID != "":
		return r, nil
	}
	return s.createOrder(ctx, r)
}

// createOrder asks the provider for an order (idempotent per reservation, so a
// retry gets the same one) and stores it.
func (s *Service) createOrder(ctx context.Context, r domain.Reservation) (domain.Reservation, error) {
	orderID, err := s.payments.CreateOrder(ctx, r.ID, r.AmountPaise)
	if err != nil {
		return domain.Reservation{}, fmt.Errorf("create payment order for %s: %w: %w", r.ID, domain.ErrUnavailable, err)
	}
	got, err := s.store.SetPaymentOrder(ctx, r.ID, s.payments.Name(), orderID)
	if err != nil {
		return domain.Reservation{}, fmt.Errorf("store payment order for %s: %w", r.ID, err)
	}
	if got.Status != domain.StatusPending && got.PaymentOrderID == "" {
		// It expired or was canceled while we asked. The order is harmless:
		// a payment against it is refunded as a late payment (N4).
		return got, fmt.Errorf("reservation %s became %s: %w", r.ID, got.Status, domain.ErrInvalidState)
	}
	return got, nil
}
