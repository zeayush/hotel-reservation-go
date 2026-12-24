package httpapi

import (
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/zeayush/hotel-reservation-go/internal/booking"
	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

// Guest reservation routes (§10). All sit behind requireUser.

type guestDTO struct {
	Name  string `json:"name"`
	Email string `json:"email,omitempty"`
	Phone string `json:"phone,omitempty"`
}

type createReservationRequest struct {
	RoomTypeID int64       `json:"room_type_id"`
	CheckIn    domain.Date `json:"check_in"`
	CheckOut   domain.Date `json:"check_out"`
	Rooms      *int        `json:"rooms"` // default 1
	Guest      guestDTO    `json:"guest"`
}

type paymentDTO struct {
	Provider string `json:"provider"`
	OrderID  string `json:"order_id"`
}

type reservationResponse struct {
	ID            uuid.UUID   `json:"id"`
	Status        string      `json:"status"`
	HotelID       int64       `json:"hotel_id"`
	RoomTypeID    int64       `json:"room_type_id"`
	CheckIn       domain.Date `json:"check_in"`
	CheckOut      domain.Date `json:"check_out"`
	Rooms         int         `json:"rooms"`
	Guest         guestDTO    `json:"guest"`
	AmountPaise   int64       `json:"amount_paise"`
	Currency      string      `json:"currency"`
	HoldExpiresAt time.Time   `json:"hold_expires_at,omitzero"`
	Source        string      `json:"source"`
	// Payment is absent until the provider order exists (Day 5), and after a
	// failed order creation until POST …/payment-order succeeds.
	Payment      *paymentDTO `json:"payment,omitempty"`
	PaidAt       time.Time   `json:"paid_at,omitzero"`
	CanceledAt   time.Time   `json:"canceled_at,omitzero"`
	CancelReason string      `json:"cancel_reason,omitempty"`
	RefundPaise  int64       `json:"refund_paise,omitempty"`
	RefundedAt   time.Time   `json:"refunded_at,omitzero"`
	CreatedAt    time.Time   `json:"created_at"`
}

// createReservation: POST /v1/reservations with Idempotency-Key and X-User-ID.
// 201 for a new hold; 200 + Idempotent-Replayed: true for a replay, with the
// reservation's current state (N2).
func (h *handlers) createReservation(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" {
		h.errs.write(w, r, errIdempotencyKeyRequired)
		return
	}
	var req createReservationRequest
	if err := decodeStrict(r, &req); err != nil {
		h.errs.write(w, r, err)
		return
	}
	rooms := 1
	if req.Rooms != nil {
		rooms = *req.Rooms
	}
	res, err := h.booking.Hold(r.Context(), booking.HoldRequest{
		RoomTypeID: req.RoomTypeID, CheckIn: req.CheckIn, CheckOut: req.CheckOut, Rooms: rooms,
		GuestID:        userFrom(r.Context()),
		Guest:          domain.Guest{Name: req.Guest.Name, Email: req.Guest.Email, Phone: req.Guest.Phone},
		IdempotencyKey: key,
	})
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	status := http.StatusCreated
	if res.Replayed {
		status = http.StatusOK
		w.Header().Set("Idempotent-Replayed", "true")
	}
	w.Header().Set("Location", "/v1/reservations/"+res.Reservation.ID.String())
	writeJSON(w, status, toReservationResponse(res.Reservation))
}

// getReservation: GET /v1/reservations/{id}. Another guest's reservation is 404.
func (h *handlers) getReservation(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		h.errs.write(w, r, domain.Invalid("id", "not a reservation id"))
		return
	}
	res, err := h.booking.Get(r.Context(), userFrom(r.Context()), id)
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toReservationResponse(res))
}

type reservationListResponse struct {
	Reservations []reservationResponse `json:"reservations"`
}

// listReservations: GET /v1/reservations, the caller's newest first.
func (h *handlers) listReservations(w http.ResponseWriter, r *http.Request) {
	list, err := h.booking.List(r.Context(), userFrom(r.Context()))
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	out := reservationListResponse{Reservations: make([]reservationResponse, len(list))}
	for i, res := range list {
		out.Reservations[i] = toReservationResponse(res)
	}
	writeJSON(w, http.StatusOK, out)
}

func toReservationResponse(r domain.Reservation) reservationResponse {
	out := reservationResponse{
		ID:           r.ID,
		Status:       string(r.Status),
		HotelID:      r.HotelID,
		RoomTypeID:   r.RoomTypeID,
		CheckIn:      r.CheckIn,
		CheckOut:     r.CheckOut,
		Rooms:        r.Rooms,
		Guest:        guestDTO{Name: r.Guest.Name, Email: r.Guest.Email, Phone: r.Guest.Phone},
		AmountPaise:  r.AmountPaise,
		Currency:     r.Currency,
		Source:       r.Source,
		PaidAt:       r.PaidAt,
		CanceledAt:   r.CanceledAt,
		CancelReason: r.CancelReason,
		RefundPaise:  r.RefundPaise,
		RefundedAt:   r.RefundedAt,
		CreatedAt:    r.CreatedAt,
	}
	if r.Status == domain.StatusPending {
		out.HoldExpiresAt = r.HoldExpiresAt
	}
	if r.PaymentOrderID != "" {
		out.Payment = &paymentDTO{Provider: r.PaymentProvider, OrderID: r.PaymentOrderID}
	}
	return out
}
