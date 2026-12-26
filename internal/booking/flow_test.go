package booking

import (
	"errors"
	"testing"
	"time"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/payment"
)

// The payment, cancel and refund flows, on the fake provider and real
// Postgres.

const tieredPolicy = `{"name":"tiered","params":{"tiers":[
	{"min_hours":168,"percent":100},{"min_hours":48,"percent":50},{"min_hours":0,"percent":0}]}}`

// pastHold moves the clock past every hold placed so far, and its grace.
func (e *env) pastHold(t *testing.T) {
	t.Helper()
	e.clock.Advance(DefaultConfig().HoldTTL + DefaultConfig().HoldGrace + 30*time.Second)
}

func TestHold_CreatesThePaymentOrder(t *testing.T) {
	t.Parallel()
	e := newEnv(t, 1)
	r := e.hold(t, "u_1")
	if r.PaymentProvider != payment.FakeName || r.PaymentOrderID == "" {
		t.Errorf("payment = %q %q, want the fake's order", r.PaymentProvider, r.PaymentOrderID)
	}
	if got := e.reservation(t, r.ID); got.PaymentOrderID != r.PaymentOrderID {
		t.Errorf("stored order %q, returned %q", got.PaymentOrderID, r.PaymentOrderID)
	}
}

// Provider order creation fails after the hold: 201 anyway, then retry.
func TestHold_OrderFailureStillHolds(t *testing.T) {
	t.Parallel()
	e := newEnv(t, 1)
	e.pay.FailNext(payment.OpCreateOrder, 1)
	res, err := e.svc.Hold(t.Context(), e.request("u_1", "k"))
	if err != nil {
		t.Fatalf("hold with the provider down: %v, want the hold anyway", err)
	}
	if res.Reservation.Status != domain.StatusPending || res.Reservation.PaymentOrderID != "" {
		t.Fatalf("hold = %+v, want PENDING without an order", res.Reservation)
	}
	wantReserved(t, e, 1, 1, 1)

	got, err := e.svc.CreatePaymentOrder(t.Context(), "u_1", res.Reservation.ID)
	if err != nil || got.PaymentOrderID == "" {
		t.Fatalf("retry the order: %+v, %v", got, err)
	}
	again, err := e.svc.CreatePaymentOrder(t.Context(), "u_1", res.Reservation.ID)
	if err != nil || again.PaymentOrderID != got.PaymentOrderID {
		t.Errorf("second retry: %q, %v; want the same order %q", again.PaymentOrderID, err, got.PaymentOrderID)
	}
}

func TestPay_HoldThenPay(t *testing.T) {
	t.Parallel()
	e := newEnv(t, 1)
	r := e.hold(t, "u_1")
	pay := e.checkout(t, r, "captured")

	res, err := e.svc.Pay(t.Context(), "u_1", r.ID, pay)
	if err != nil || res.Outcome != PayPaid {
		t.Fatalf("pay = %+v, %v", res, err)
	}
	got := e.reservation(t, r.ID)
	if got.Status != domain.StatusPaid || got.PaymentID != pay || got.PaidAt.IsZero() {
		t.Errorf("after pay: %+v", got)
	}
	wantReserved(t, e, 1, 1, 1) // PAID still holds the room

	// The same payment again is a no-op.
	again, err := e.svc.Pay(t.Context(), "u_1", r.ID, pay)
	if err != nil || again.Outcome != PayPaid || !again.Reservation.UpdatedAt.Equal(got.UpdatedAt) {
		t.Errorf("same payment again = %+v, %v; want PAID, unchanged", again, err)
	}
	wantKinds(t, e, r.ID, domain.KindBookingHeld, domain.KindHoldExpiring,
		domain.KindBookingConfirmed, domain.KindCheckinReminder)
	if ids := e.releasedIDs(); len(ids) != 0 {
		t.Errorf("OnRelease called for %v; a payment frees nothing", ids)
	}
	e.wantNoViolations(t)
}

func TestPay_FailedPaymentRejectsAndFreesTheRoom(t *testing.T) {
	t.Parallel()
	e := newEnv(t, 1)
	r := e.hold(t, "u_1")
	res, err := e.svc.Pay(t.Context(), "u_1", r.ID, e.checkout(t, r, "failed"))
	if err != nil || res.Outcome != PayRejected {
		t.Fatalf("pay = %+v, %v", res, err)
	}
	if got := e.reservation(t, r.ID); got.Status != domain.StatusRejected || got.CancelReason != domain.CancelPaymentFailed {
		t.Errorf("after a failed payment: %s (%s)", got.Status, got.CancelReason)
	}
	wantReserved(t, e, 0, 0, 0)
	wantKinds(t, e, r.ID, domain.KindBookingHeld, domain.KindHoldExpiring) // no template for REJECTED
	if ids := e.releasedIDs(); len(ids) != 1 || ids[0] != r.ID {
		t.Errorf("OnRelease calls = %v, want [%s]", ids, r.ID)
	}
	e.hold(t, "u_2") // the room is free again
	e.wantNoViolations(t)
}

func TestPay_RejectsAPaymentOfAnotherOrderOrAmount(t *testing.T) {
	t.Parallel()
	e := newEnv(t, 2)
	r := e.hold(t, "u_1")
	other := e.hold(t, "u_2")

	for name, id := range map[string]string{
		"unknown":       "pay_fake_404",
		"another order": e.checkout(t, other, "captured"),
	} {
		_, err := e.svc.Pay(t.Context(), "u_1", r.ID, id)
		var ve *domain.ValidationError
		if !errors.As(err, &ve) {
			t.Errorf("%s: err = %v, want a validation error", name, err)
		}
	}
	e.pay.SetPayment(payment.Payment{ID: "pay_short", OrderID: r.PaymentOrderID, AmountPaise: 1, Status: payment.StatusCaptured})
	if _, err := e.svc.Pay(t.Context(), "u_1", r.ID, "pay_short"); err == nil {
		t.Error("a payment for the wrong amount was accepted")
	}
	if got := e.reservation(t, r.ID); got.Status != domain.StatusPending {
		t.Errorf("status = %s, want PENDING untouched", got.Status)
	}
}

func TestPay_UnsettledPaymentIsInProgress(t *testing.T) {
	t.Parallel()
	e := newEnv(t, 1)
	r := e.hold(t, "u_1")
	e.pay.SetPayment(payment.Payment{ID: "pay_auth", OrderID: r.PaymentOrderID, AmountPaise: r.AmountPaise, Status: payment.StatusAuthorized})
	res, err := e.svc.Pay(t.Context(), "u_1", r.ID, "pay_auth")
	if err != nil || res.Outcome != PayInProgress || res.Reservation.Status != domain.StatusPending {
		t.Errorf("authorized payment = %+v, %v; want in progress, still PENDING", res, err)
	}
}

// An unpaid hold past its grace is canceled and its room freed.
func TestExpire_UnpaidHoldIsCanceled(t *testing.T) {
	t.Parallel()
	e := newEnv(t, 1, withClock())
	r := e.hold(t, "u_1")

	if n, err := e.svc.ExpireHolds(t.Context()); err != nil || n != 0 {
		t.Fatalf("before the hold ends: expired %d, %v", n, err)
	}
	e.pastHold(t)
	if n, err := e.svc.ExpireHolds(t.Context()); err != nil || n != 1 {
		t.Fatalf("after the hold and grace: expired %d, %v; want 1", n, err)
	}
	got := e.reservation(t, r.ID)
	if got.Status != domain.StatusCanceled || got.CancelReason != domain.CancelPaymentTimeout || got.RefundPaise != 0 {
		t.Errorf("expired = %s %s refund %d", got.Status, got.CancelReason, got.RefundPaise)
	}
	wantReserved(t, e, 0, 0, 0)
	if n, _ := e.svc.ExpireHolds(t.Context()); n != 0 {
		t.Errorf("second run expired %d, want 0", n)
	}
	wantKinds(t, e, r.ID, domain.KindBookingHeld, domain.KindHoldExpiring, domain.KindHoldExpired)
	if ids := e.releasedIDs(); len(ids) != 1 || ids[0] != r.ID {
		t.Errorf("OnRelease calls = %v, want [%s] once", ids, r.ID)
	}
	e.wantNoViolations(t)
}

// A payment inside the grace period is accepted.
func TestPay_InsideTheGraceIsAccepted(t *testing.T) {
	t.Parallel()
	e := newEnv(t, 1, withClock())
	r := e.hold(t, "u_1")
	pay := e.checkout(t, r, "captured")
	e.clock.Advance(DefaultConfig().HoldTTL + time.Second) // past the hold, inside the grace
	if n, _ := e.svc.ExpireHolds(t.Context()); n != 0 {
		t.Fatalf("expired %d inside the grace", n)
	}
	if res, err := e.svc.Pay(t.Context(), "u_1", r.ID, pay); err != nil || res.Outcome != PayPaid {
		t.Errorf("pay inside the grace = %+v, %v", res, err)
	}
}

// The hold is gone, so the guest gets all their money back.
func TestPay_AfterExpiryIsRefundedInFull(t *testing.T) {
	t.Parallel()
	e := newEnv(t, 1, withClock())
	r := e.hold(t, "u_1")
	pay := e.checkout(t, r, "captured") // the guest paid, but we hear late
	e.pastHold(t)
	if n, err := e.svc.ExpireHolds(t.Context()); err != nil || n != 1 {
		t.Fatalf("expire: %d, %v", n, err)
	}

	res, err := e.svc.Pay(t.Context(), "u_1", r.ID, pay)
	if err != nil || res.Outcome != PayLateRefunded {
		t.Fatalf("late pay = %+v, %v; want PayLateRefunded", res, err)
	}
	got := e.reservation(t, r.ID)
	if got.Status != domain.StatusRefunded || got.RefundPaise != r.AmountPaise || got.PaymentID != pay || got.RefundID == "" {
		t.Errorf("after a late payment: %+v", got)
	}
	if refunded := e.pay.Refunded(pay); refunded != r.AmountPaise {
		t.Errorf("provider refunded %d, want %d", refunded, r.AmountPaise)
	}
	wantReserved(t, e, 0, 0, 0) // the room isn't taken back

	again, err := e.svc.Pay(t.Context(), "u_1", r.ID, pay)
	if err != nil || again.Outcome != PayLateRefunded || e.pay.Refunded(pay) != r.AmountPaise {
		t.Errorf("late payment again = %+v, %v; want the same answer and no second refund", again, err)
	}
	wantKinds(t, e, r.ID, domain.KindBookingHeld, domain.KindHoldExpiring, domain.KindHoldExpired,
		domain.KindLatePaymentRefunded)
}

func TestCancel_PendingIsCanceledWithoutRefund(t *testing.T) {
	t.Parallel()
	e := newEnv(t, 1)
	r := e.hold(t, "u_1")
	res, err := e.svc.Cancel(t.Context(), "u_1", r.ID)
	if err != nil || res.RefundPending || res.Reservation.Status != domain.StatusCanceled ||
		res.Reservation.CancelReason != domain.CancelGuest || res.Reservation.RefundPaise != 0 {
		t.Fatalf("cancel = %+v, %v", res, err)
	}
	wantReserved(t, e, 0, 0, 0)

	again, err := e.svc.Cancel(t.Context(), "u_1", r.ID)
	if err != nil || again.Reservation.Status != domain.StatusCanceled {
		t.Errorf("cancel again = %+v, %v; want the canceled reservation", again, err)
	}
	wantReserved(t, e, 0, 0, 0) // released once
	wantKinds(t, e, r.ID, domain.KindBookingHeld, domain.KindHoldExpiring, domain.KindBookingCancelled)
	if ids := e.releasedIDs(); len(ids) != 1 {
		t.Errorf("OnRelease calls = %v, want one", ids)
	}
	e.wantNoViolations(t)
}

func TestCancel_AnotherGuestsReservationIsNotFound(t *testing.T) {
	t.Parallel()
	e := newEnv(t, 1)
	r := e.hold(t, "u_1")
	if _, err := e.svc.Cancel(t.Context(), "u_2", r.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
	wantReserved(t, e, 1, 1, 1)
}

// 3 days before check-in, the tiered policy refunds 50%.
func TestCancel_TieredThreeDaysBeforeRefundsHalf(t *testing.T) {
	t.Parallel()
	e := newEnv(t, 1, withClock(), withPolicy(tieredPolicy))
	r := e.paid(t, "u_1")
	e.clock.Set(e.checkinAt().Add(-72 * time.Hour))

	res, err := e.svc.Cancel(t.Context(), "u_1", r.ID)
	if err != nil || res.RefundPending {
		t.Fatalf("cancel = %+v, %v", res, err)
	}
	got := e.reservation(t, r.ID)
	if want := r.AmountPaise / 2; got.Status != domain.StatusRefunded || got.RefundPaise != want || got.RefundID == "" {
		t.Errorf("after cancel: %s refund %d (id %q), want REFUNDED %d", got.Status, got.RefundPaise, got.RefundID, want)
	}
	if refunded := e.pay.Refunded(r.PaymentID); refunded != r.AmountPaise/2 {
		t.Errorf("provider refunded %d", refunded)
	}
	wantReserved(t, e, 0, 0, 0)
	e.wantNoViolations(t)
}

// A policy that refunds nothing leaves the reservation CANCELED, not REFUNDED.
func TestCancel_NoRefundStaysCanceled(t *testing.T) {
	t.Parallel()
	e := newEnv(t, 1, withPolicy(`{"name":"none"}`))
	r := e.paid(t, "u_1")
	res, err := e.svc.Cancel(t.Context(), "u_1", r.ID)
	if err != nil || res.RefundPending || res.Reservation.Status != domain.StatusCanceled || res.Reservation.RefundPaise != 0 {
		t.Errorf("cancel = %+v, %v", res, err)
	}
	wantReserved(t, e, 0, 0, 0)
}

func TestCancel_AfterCheckinIsNotAllowed(t *testing.T) {
	t.Parallel()
	e := newEnv(t, 1, withClock(), withPolicy(`{"name":"no_after_checkin","params":{"inner":`+tieredPolicy+`}}`))
	r := e.paid(t, "u_1")
	e.clock.Set(e.checkinAt().Add(time.Hour))

	if _, err := e.svc.Cancel(t.Context(), "u_1", r.ID); !errors.Is(err, domain.ErrCancellationNotAllowed) {
		t.Fatalf("err = %v, want ErrCancellationNotAllowed", err)
	}
	if got := e.reservation(t, r.ID); got.Status != domain.StatusPaid {
		t.Errorf("status = %s, want PAID untouched", got.Status)
	}
	wantReserved(t, e, 1, 1, 1)
}

// The refund call fails; the reservation stays CANCELED with the refund
// owed, and the job lands it later with the same idempotency key.
func TestCancel_RefundProviderDownIsRetriedByTheJob(t *testing.T) {
	t.Parallel()
	e := newEnv(t, 1, withClock())
	r := e.paid(t, "u_1")
	e.pay.FailNext(payment.OpRefund, 2)

	res, err := e.svc.Cancel(t.Context(), "u_1", r.ID)
	if err != nil || !res.RefundPending {
		t.Fatalf("cancel = %+v, %v; want the refund pending", res, err)
	}
	got := e.reservation(t, r.ID)
	if got.Status != domain.StatusCanceled || got.RefundPaise != r.AmountPaise || got.RefundID != "" {
		t.Fatalf("after a failed refund: %+v", got)
	}
	wantReserved(t, e, 0, 0, 0) // the room is freed whatever the refund does

	// Not due yet: the inline attempt has a minute's head start.
	if n, err := e.svc.RetryRefunds(t.Context()); err != nil || n != 0 {
		t.Fatalf("immediately: %d settled, %v", n, err)
	}
	e.clock.Advance(2 * time.Minute)
	if n, err := e.svc.RetryRefunds(t.Context()); err != nil || n != 0 {
		t.Fatalf("second failure: %d settled, %v; want 0 (the provider is still down)", n, err)
	}
	e.clock.Advance(5 * time.Minute) // past the backoff
	if n, err := e.svc.RetryRefunds(t.Context()); err != nil || n != 1 {
		t.Fatalf("provider back: %d settled, %v; want 1", n, err)
	}
	if got := e.reservation(t, r.ID); got.Status != domain.StatusRefunded || got.RefundID == "" {
		t.Errorf("after the retry: %s %q", got.Status, got.RefundID)
	}
	if refunded := e.pay.Refunded(r.PaymentID); refunded != r.AmountPaise {
		t.Errorf("provider refunded %d, want exactly %d once", refunded, r.AmountPaise)
	}
}

// A DELETE on a CANCELED reservation with a refund owed retries the refund.
func TestCancel_AgainRetriesAnOwedRefund(t *testing.T) {
	t.Parallel()
	e := newEnv(t, 1)
	r := e.paid(t, "u_1")
	e.pay.FailNext(payment.OpRefund, 1)
	if res, _ := e.svc.Cancel(t.Context(), "u_1", r.ID); !res.RefundPending {
		t.Fatal("want the refund pending")
	}
	res, err := e.svc.Cancel(t.Context(), "u_1", r.ID)
	if err != nil || res.RefundPending || res.Reservation.Status != domain.StatusRefunded {
		t.Errorf("second DELETE = %+v, %v; want REFUNDED", res, err)
	}
	wantReserved(t, e, 0, 0, 0)
}

// Staff cancel ignores the policy and refunds in full.
func TestStaffCancel_RefundsInFull(t *testing.T) {
	t.Parallel()
	e := newEnv(t, 1, withPolicy(`{"name":"none"}`))
	r := e.paid(t, "u_1")
	res, err := e.svc.StaffCancel(t.Context(), r.ID)
	if err != nil || res.Reservation.Status != domain.StatusRefunded ||
		res.Reservation.RefundPaise != r.AmountPaise || res.Reservation.CancelReason != domain.CancelStaff {
		t.Errorf("staff cancel = %+v, %v", res, err)
	}
	wantReserved(t, e, 0, 0, 0)
	wantKinds(t, e, r.ID, domain.KindBookingHeld, domain.KindHoldExpiring, domain.KindBookingConfirmed,
		domain.KindCheckinReminder, domain.KindBookingCancelled, domain.KindRefundProcessed)
}

// A cancel racing a payment. Conditional updates: one wins, the other
// re-reads, and the room is released exactly once.
func TestCancel_RacesPayment(t *testing.T) {
	t.Parallel()
	for range 5 {
		e := newEnv(t, 1)
		r := e.hold(t, "u_1")
		pay := e.checkout(t, r, "captured")
		start := make(chan struct{})
		done := make(chan error, 2)
		go func() { <-start; _, err := e.svc.Pay(t.Context(), "u_1", r.ID, pay); done <- err }()
		go func() { <-start; _, err := e.svc.Cancel(t.Context(), "u_1", r.ID); done <- err }()
		close(start)
		for range 2 {
			if err := <-done; err != nil {
				t.Error(err)
			}
		}
		got := e.reservation(t, r.ID)
		switch got.Status {
		case domain.StatusPaid:
			// Whichever goes first, the cancel ends it: a cancel that loses
			// to the payment re-reads and cancels the PAID reservation, and a
			// payment that loses is refunded as a late payment.
			t.Errorf("both finished and the reservation is still PAID")
		case domain.StatusCanceled, domain.StatusRefunded:
		case domain.StatusPending, domain.StatusRejected:
			t.Errorf("status = %s", got.Status)
		}
		wantReserved(t, e, 0, 0, 0)
		e.wantNoViolations(t)
	}
}
