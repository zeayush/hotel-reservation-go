// Package payment talks to the payment provider (IMPLEMENTATION_PLAN.md §6.2).
// The provider is the source of truth for whether money moved: the pay flow
// fetches the payment from it rather than trusting what the client claims.
//
// The fake (fake.go) is the only provider. The payment orchestrator from the
// curriculum's Payments chapter plugs in behind Provider later (§19).
package payment

import (
	"context"
	"errors"

	"github.com/google/uuid"
)

// Status is a payment's state at the provider.
type Status string

// Payment statuses. Only captured and failed are final.
const (
	StatusCreated    Status = "created"
	StatusAuthorized Status = "authorized"
	StatusCaptured   Status = "captured"
	StatusFailed     Status = "failed"
)

// Payment is one attempt to pay an order.
type Payment struct {
	ID          string
	OrderID     string
	AmountPaise int64
	Status      Status
}

// ErrUnknownPayment is a payment ID the provider has never issued.
var ErrUnknownPayment = errors.New("payment: unknown payment")

// Provider is a payment gateway. It is one of the interfaces declared by its
// implementation rather than its consumer (§16.3), because the implementation
// is chosen at run time.
type Provider interface {
	// Name is stored on the reservation as payment_provider.
	Name() string
	// CreateOrder opens an order for the reservation. It is idempotent per
	// reservation: a second call returns the first order.
	CreateOrder(ctx context.Context, reservationID uuid.UUID, amountPaise int64) (orderID string, err error)
	// Payment returns a payment's current state, or ErrUnknownPayment.
	Payment(ctx context.Context, paymentID string) (Payment, error)
	// Refund returns amountPaise of a captured payment. It is idempotent per
	// idempotencyKey: a retry returns the first refund's ID and moves no more
	// money.
	Refund(ctx context.Context, paymentID string, amountPaise int64, idempotencyKey string) (refundID string, err error)
}
