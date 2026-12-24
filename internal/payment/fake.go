package payment

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"

	"github.com/google/uuid"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

// FakeName is the fake's payment_provider value.
const FakeName = "fake"

// ErrInjected is the error a Fail* call makes the fake return.
var ErrInjected = errors.New("payment: injected failure")

// Op names a Fake operation, for failure injection.
type Op int

// The operations a test can make fail.
const (
	OpCreateOrder Op = iota
	OpPayment
	OpRefund
)

// Fake is an in-memory provider (§6.2): development and tests only, and
// everything is lost on restart. Orders are order_fake_<n>, payments
// pay_fake_<n>, refunds rfnd_fake_<n>. Checkout stands in for the gateway's
// checkout page. It is safe for concurrent use.
type Fake struct {
	mu            sync.Mutex
	seq           int
	orders        map[string]*fakeOrder
	byReservation map[uuid.UUID]string
	payments      map[string]Payment
	refunds       map[string]fakeRefund // by idempotency key
	fail          map[Op]int            // calls left to fail
}

type fakeOrder struct {
	id          string
	amountPaise int64
	capturedBy  string // the order's one captured payment
}

type fakeRefund struct {
	id          string
	paymentID   string
	amountPaise int64
}

// NewFake returns an empty Fake.
func NewFake() *Fake {
	return &Fake{
		orders:        map[string]*fakeOrder{},
		byReservation: map[uuid.UUID]string{},
		payments:      map[string]Payment{},
		refunds:       map[string]fakeRefund{},
		fail:          map[Op]int{},
	}
}

// Name implements Provider.
func (*Fake) Name() string { return FakeName }

// FailNext makes the next n calls of op return ErrInjected.
func (f *Fake) FailNext(op Op, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail[op] = n
}

// injected reports whether this call of op fails. Call it with f.mu held.
func (f *Fake) injected(op Op) bool {
	if f.fail[op] > 0 {
		f.fail[op]--
		return true
	}
	return false
}

func (f *Fake) next(prefix string) string {
	f.seq++
	return prefix + strconv.Itoa(f.seq)
}

// CreateOrder implements Provider.
func (f *Fake) CreateOrder(_ context.Context, reservationID uuid.UUID, amountPaise int64) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.injected(OpCreateOrder) {
		return "", ErrInjected
	}
	if id, ok := f.byReservation[reservationID]; ok {
		if o := f.orders[id]; o.amountPaise != amountPaise {
			return "", fmt.Errorf("payment: order %s is for %d paise, not %d", id, o.amountPaise, amountPaise)
		}
		return id, nil
	}
	id := f.next("order_fake_")
	f.orders[id] = &fakeOrder{id: id, amountPaise: amountPaise}
	f.byReservation[reservationID] = id
	return id, nil
}

// Checkout pays the order, as the guest would on the gateway's page, and
// returns the payment's ID. outcome is "captured" or "failed". An order takes
// one captured payment; a second is domain.ErrConflict.
func (f *Fake) Checkout(_ context.Context, orderID, outcome string) (string, error) {
	st := Status(outcome)
	if st != StatusCaptured && st != StatusFailed {
		return "", domain.Invalid("outcome", "want captured or failed, got %q", outcome)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	o, ok := f.orders[orderID]
	if !ok {
		return "", fmt.Errorf("order %q: %w", orderID, domain.ErrNotFound)
	}
	if st == StatusCaptured && o.capturedBy != "" {
		return "", fmt.Errorf("order %s already paid by %s: %w", orderID, o.capturedBy, domain.ErrConflict)
	}
	id := f.next("pay_fake_")
	f.payments[id] = Payment{ID: id, OrderID: orderID, AmountPaise: o.amountPaise, Status: st}
	if st == StatusCaptured {
		o.capturedBy = id
	}
	return id, nil
}

// SetPayment stores p as is, for tests that need a status Checkout can't
// produce (authorized) or a payment for the wrong amount.
func (f *Fake) SetPayment(p Payment) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.payments[p.ID] = p
}

// Payment implements Provider.
func (f *Fake) Payment(_ context.Context, paymentID string) (Payment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.injected(OpPayment) {
		return Payment{}, ErrInjected
	}
	p, ok := f.payments[paymentID]
	if !ok {
		return Payment{}, fmt.Errorf("%q: %w", paymentID, ErrUnknownPayment)
	}
	return p, nil
}

// Refund implements Provider. The refunds of one payment can't add up to more
// than it captured.
func (f *Fake) Refund(_ context.Context, paymentID string, amountPaise int64, key string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.injected(OpRefund) {
		return "", ErrInjected
	}
	if r, ok := f.refunds[key]; ok {
		if r.paymentID != paymentID || r.amountPaise != amountPaise {
			return "", fmt.Errorf("payment: refund key %q reused for a different refund", key)
		}
		return r.id, nil
	}
	p, ok := f.payments[paymentID]
	if !ok {
		return "", fmt.Errorf("%q: %w", paymentID, ErrUnknownPayment)
	}
	if p.Status != StatusCaptured {
		return "", fmt.Errorf("payment: %s is %s, not captured", paymentID, p.Status)
	}
	if amountPaise <= 0 || f.refundedLocked(paymentID)+amountPaise > p.AmountPaise {
		return "", fmt.Errorf("payment: refund of %d exceeds what is left of %s", amountPaise, paymentID)
	}
	r := fakeRefund{id: f.next("rfnd_fake_"), paymentID: paymentID, amountPaise: amountPaise}
	f.refunds[key] = r
	return r.id, nil
}

// Refunded returns how much of the payment has been refunded.
func (f *Fake) Refunded(paymentID string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.refundedLocked(paymentID)
}

func (f *Fake) refundedLocked(paymentID string) int64 {
	var sum int64
	for _, r := range f.refunds {
		if r.paymentID == paymentID {
			sum += r.amountPaise
		}
	}
	return sum
}

var _ Provider = (*Fake)(nil)
