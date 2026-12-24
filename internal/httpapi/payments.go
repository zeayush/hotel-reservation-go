package httpapi

import (
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/zeayush/hotel-reservation-go/internal/booking"
	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

// Pay, cancel and the fake provider's checkout (§6.2, §6.3, §10).

func reservationID(r *http.Request) (uuid.UUID, error) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		return uuid.Nil, domain.Invalid("id", "not a reservation id")
	}
	return id, nil
}

// createPaymentOrder: POST /v1/reservations/{id}/payment-order. It creates the
// provider order if the hold's creation failed, and returns the reservation
// with its payment details.
func (h *handlers) createPaymentOrder(w http.ResponseWriter, r *http.Request) {
	id, err := reservationID(r)
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	res, err := h.booking.CreatePaymentOrder(r.Context(), userFrom(r.Context()), id)
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toReservationResponse(res))
}

type payRequest struct {
	PaymentID string `json:"payment_id"`
}

// pay: POST /v1/reservations/{id}/payment with {"payment_id"}. 200 when paid or
// rejected; 202 while the provider hasn't settled; 409 INVALID_STATE when the
// payment came after the hold lapsed and is refunded in full (N4).
func (h *handlers) pay(w http.ResponseWriter, r *http.Request) {
	id, err := reservationID(r)
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	var req payRequest
	if err := decodeStrict(r, &req); err != nil {
		h.errs.write(w, r, err)
		return
	}
	res, err := h.booking.Pay(r.Context(), userFrom(r.Context()), id, req.PaymentID)
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	switch res.Outcome {
	case booking.PayLateRefunded:
		h.errs.write(w, r, errLatePayment)
	case booking.PayInProgress:
		writeJSON(w, http.StatusAccepted, toReservationResponse(res.Reservation))
	case booking.PayPaid, booking.PayRejected, booking.PayUnchanged:
		writeJSON(w, http.StatusOK, toReservationResponse(res.Reservation))
	}
}

// cancelReservation: DELETE /v1/reservations/{id}, the guest's cancel. 200, or
// 202 when a refund is owed but the provider hasn't accepted it yet.
func (h *handlers) cancelReservation(w http.ResponseWriter, r *http.Request) {
	id, err := reservationID(r)
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	res, err := h.booking.Cancel(r.Context(), userFrom(r.Context()), id)
	h.writeCancel(w, r, res, err)
}

// staffCancel: DELETE /v1/admin/reservations/{id} (F18): no policy, a full
// refund.
func (h *handlers) staffCancel(w http.ResponseWriter, r *http.Request) {
	id, err := reservationID(r)
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	res, err := h.booking.StaffCancel(r.Context(), id)
	h.writeCancel(w, r, res, err)
}

func (h *handlers) writeCancel(w http.ResponseWriter, r *http.Request, res booking.CancelResult, err error) {
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	status := http.StatusOK
	if res.RefundPending {
		status = http.StatusAccepted
	}
	writeJSON(w, status, toReservationResponse(res.Reservation))
}

type fakeCheckoutRequest struct {
	Outcome string `json:"outcome"`
}

type fakeCheckoutResponse struct {
	PaymentID string `json:"payment_id"`
}

// fakeCheckoutPay: POST /v1/dev/fake-checkout/{orderID} with
// {"outcome":"captured"|"failed"}, standing in for a gateway's checkout page.
// Mounted only with ENABLE_DEV_ENDPOINTS.
func (h *handlers) fakeCheckoutPay(w http.ResponseWriter, r *http.Request) {
	var req fakeCheckoutRequest
	if err := decodeStrict(r, &req); err != nil {
		h.errs.write(w, r, err)
		return
	}
	paymentID, err := h.fakeCheckout(r.Context(), r.PathValue("orderID"), strings.TrimSpace(req.Outcome))
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, fakeCheckoutResponse{PaymentID: paymentID})
}
