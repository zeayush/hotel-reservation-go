package payment

import (
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

func TestFakeCreateOrderIsIdempotentPerReservation(t *testing.T) {
	f, ctx, res := NewFake(), t.Context(), uuid.New()
	a, err := f.CreateOrder(ctx, res, 1000)
	if err != nil {
		t.Fatal(err)
	}
	b, err := f.CreateOrder(ctx, res, 1000)
	if err != nil || a != b {
		t.Fatalf("second order = %q, %v; want %q", b, err, a)
	}
	if _, err := f.CreateOrder(ctx, res, 999); err == nil {
		t.Error("same reservation, different amount: want an error")
	}
}

func TestFakeCheckoutCapturesOnce(t *testing.T) {
	f, ctx := NewFake(), t.Context()
	order, _ := f.CreateOrder(ctx, uuid.New(), 1000)

	failed, err := f.Checkout(ctx, order, "failed")
	if err != nil {
		t.Fatal(err)
	}
	paid, err := f.Checkout(ctx, order, "captured")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Checkout(ctx, order, "captured"); !errors.Is(err, domain.ErrConflict) {
		t.Errorf("second capture: err = %v, want ErrConflict", err)
	}
	for id, want := range map[string]Status{failed: StatusFailed, paid: StatusCaptured} {
		p, err := f.Payment(ctx, id)
		if err != nil || p.Status != want || p.OrderID != order || p.AmountPaise != 1000 {
			t.Errorf("payment %s = %+v, %v; want %s of %s for 1000", id, p, err, want, order)
		}
	}
	if _, err := f.Checkout(ctx, "order_fake_404", "captured"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("unknown order: err = %v, want ErrNotFound", err)
	}
	if _, err := f.Checkout(ctx, order, "maybe"); err == nil {
		t.Error("bad outcome: want a validation error")
	}
	if _, err := f.Payment(ctx, "pay_fake_404"); !errors.Is(err, ErrUnknownPayment) {
		t.Errorf("unknown payment: err = %v", err)
	}
}

func TestFakeRefund(t *testing.T) {
	f, ctx := NewFake(), t.Context()
	order, _ := f.CreateOrder(ctx, uuid.New(), 1000)
	pay, _ := f.Checkout(ctx, order, "captured")

	a, err := f.Refund(ctx, pay, 600, "k1")
	if err != nil {
		t.Fatal(err)
	}
	b, err := f.Refund(ctx, pay, 600, "k1")
	if err != nil || a != b {
		t.Fatalf("retry = %q, %v; want %q", b, err, a)
	}
	if got := f.Refunded(pay); got != 600 {
		t.Errorf("refunded = %d, want 600 (a retry moves no money)", got)
	}
	if _, err := f.Refund(ctx, pay, 500, "k2"); err == nil {
		t.Error("refunds over the captured amount: want an error")
	}
	if _, err := f.Refund(ctx, pay, 400, "k2"); err != nil {
		t.Errorf("the remaining 400: %v", err)
	}
}

func TestFakeFailNext(t *testing.T) {
	f, ctx := NewFake(), t.Context()
	f.FailNext(OpCreateOrder, 2)
	for range 2 {
		if _, err := f.CreateOrder(ctx, uuid.New(), 1); !errors.Is(err, ErrInjected) {
			t.Fatalf("err = %v, want ErrInjected", err)
		}
	}
	if _, err := f.CreateOrder(ctx, uuid.New(), 1); err != nil {
		t.Fatalf("third call: %v", err)
	}
}
