package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/zeayush/hotel-reservation-go/internal/booking"
	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

var guest = map[string]string{"X-User-ID": "u_123"}

func payCall(body string) call {
	return call{method: "POST", path: "/v1/reservations/" + resID.String() + "/payment", body: body, header: guest}
}

func TestPayStatuses(t *testing.T) {
	tests := []struct {
		outcome booking.PayOutcome
		status  int
	}{
		{booking.PayPaid, http.StatusOK},
		{booking.PayRejected, http.StatusOK},
		{booking.PayUnchanged, http.StatusOK},
		{booking.PayInProgress, http.StatusAccepted},
		{booking.PayLateRefunded, http.StatusConflict},
	}
	for _, tt := range tests {
		h := newHarness(t)
		h.booking.pay = func(guestID string, id uuid.UUID, paymentID string) (booking.PayResult, error) {
			if guestID != "u_123" || id != resID || paymentID != "pay_fake_1" {
				t.Errorf("Pay(%s, %s, %s)", guestID, id, paymentID)
			}
			return booking.PayResult{Reservation: domain.Reservation{ID: id}, Outcome: tt.outcome}, nil
		}
		rec := h.do(t, payCall(`{"payment_id":"pay_fake_1"}`))
		wantStatus(t, rec, tt.status)
		if tt.status == http.StatusConflict {
			if d := decodeErr(t, rec); d.Code != "INVALID_STATE" {
				t.Errorf("late payment: code = %s, want INVALID_STATE", d.Code)
			}
		}
	}
}

func TestPayErrors(t *testing.T) {
	h := newHarness(t)
	h.booking.pay = func(string, uuid.UUID, string) (booking.PayResult, error) {
		return booking.PayResult{}, domain.Invalid("payment_id", "unknown payment")
	}
	wantStatus(t, h.do(t, payCall(`{"payment_id":"nope"}`)), http.StatusBadRequest)
	wantStatus(t, h.do(t, payCall(`{"payment":"x"}`)), http.StatusBadRequest) // unknown field
	wantStatus(t, h.do(t, call{method: "POST", path: "/v1/reservations/x/payment", body: `{}`, header: guest}), http.StatusBadRequest)
}

func TestCancelStatuses(t *testing.T) {
	h := newHarness(t)
	h.booking.cancel = func(guestID string, id uuid.UUID) (booking.CancelResult, error) {
		switch guestID {
		case "u_pending":
			return booking.CancelResult{Reservation: domain.Reservation{ID: id}, RefundPending: true}, nil
		case "u_veto":
			return booking.CancelResult{}, fmt.Errorf("cancel: %w", domain.ErrCancellationNotAllowed)
		}
		return booking.CancelResult{Reservation: domain.Reservation{ID: id, Status: domain.StatusRefunded}}, nil
	}
	del := func(user string) call {
		return call{method: "DELETE", path: "/v1/reservations/" + resID.String(), header: map[string]string{"X-User-ID": user}}
	}
	wantStatus(t, h.do(t, del("u_123")), http.StatusOK)
	wantStatus(t, h.do(t, del("u_pending")), http.StatusAccepted)
	rec := h.do(t, del("u_veto"))
	wantStatus(t, rec, http.StatusConflict)
	if d := decodeErr(t, rec); d.Code != "CANCELLATION_NOT_ALLOWED" {
		t.Errorf("code = %s", d.Code)
	}
}

func TestStaffCancelNeedsAdmin(t *testing.T) {
	h := newHarness(t)
	called := false
	h.booking.staffCancel = func(id uuid.UUID) (booking.CancelResult, error) {
		called = true
		return booking.CancelResult{Reservation: domain.Reservation{ID: id}}, nil
	}
	path := "/v1/admin/reservations/" + resID.String()
	wantStatus(t, h.do(t, call{method: "DELETE", path: path, header: guest}), http.StatusUnauthorized)
	if called {
		t.Fatal("staff cancel ran without the admin key")
	}
	wantStatus(t, h.do(t, call{method: "DELETE", path: path, admin: true}), http.StatusOK)
}

func TestPaymentOrder(t *testing.T) {
	h := newHarness(t)
	h.booking.order = func(_ string, id uuid.UUID) (domain.Reservation, error) {
		return domain.Reservation{ID: id, Status: domain.StatusPending, PaymentProvider: "fake", PaymentOrderID: "order_fake_1"}, nil
	}
	rec := h.do(t, call{method: "POST", path: "/v1/reservations/" + resID.String() + "/payment-order", header: guest})
	wantStatus(t, rec, http.StatusOK)
	var body reservationResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Payment == nil || body.Payment.OrderID != "order_fake_1" {
		t.Errorf("body = %s (%v)", rec.Body.String(), err)
	}
}

func TestFakeCheckoutMountedOnlyWhenSet(t *testing.T) {
	h := newHarness(t)
	wantStatus(t, h.do(t, call{method: "POST", path: "/v1/dev/fake-checkout/order_fake_1", body: `{"outcome":"captured"}`}), http.StatusNotFound)

	srv := New(Deps{
		Log: slog.New(slog.DiscardHandler), Catalog: h.catalog, Rates: h.rates, Inventory: h.inv, Booking: h.booking,
		Waitlist:     h.waitlist,
		PingPostgres: func(context.Context) error { return nil }, AdminKey: testAdminKey,
		FakeCheckout: func(_ context.Context, orderID, outcome string) (string, error) {
			if orderID != "order_fake_1" || outcome != "captured" {
				t.Errorf("FakeCheckout(%s, %s)", orderID, outcome)
			}
			return "pay_fake_2", nil
		},
	})
	h.srv = srv
	rec := h.do(t, call{method: "POST", path: "/v1/dev/fake-checkout/order_fake_1", body: `{"outcome":"captured"}`})
	wantStatus(t, rec, http.StatusOK)
	if rec.Body.String() != `{"payment_id":"pay_fake_2"}` {
		t.Errorf("body = %s", rec.Body.String())
	}
}
