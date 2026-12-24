package httpapi

import (
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/waitlist"
)

// Guest waitlist routes (§6.6, F19). All sit behind requireUser.

type joinWaitlistRequest struct {
	RoomTypeID int64       `json:"room_type_id"`
	CheckIn    domain.Date `json:"check_in"`
	CheckOut   domain.Date `json:"check_out"`
	Rooms      *int        `json:"rooms"` // default 1
	Guest      guestDTO    `json:"guest"`
}

type waitlistEntryResponse struct {
	ID         uuid.UUID   `json:"id"`
	Status     string      `json:"status"`
	HotelID    int64       `json:"hotel_id"`
	RoomTypeID int64       `json:"room_type_id"`
	CheckIn    domain.Date `json:"check_in"`
	CheckOut   domain.Date `json:"check_out"`
	Rooms      int         `json:"rooms"`
	Guest      guestDTO    `json:"guest"`
	// OfferedReservationID is the offer's hold, once the entry was OFFERED.
	OfferedReservationID *uuid.UUID `json:"offered_reservation_id,omitempty"`
	CreatedAt            time.Time  `json:"created_at"`
	UpdatedAt            time.Time  `json:"updated_at"`
}

// joinWaitlist: POST /v1/waitlist. 201 for a new entry; 200 with the live
// entry if the guest already waits for the stay. A stay with room is 409
// AVAILABLE_BOOK_DIRECTLY.
func (h *handlers) joinWaitlist(w http.ResponseWriter, r *http.Request) {
	var req joinWaitlistRequest
	if err := decodeStrict(r, &req); err != nil {
		h.errs.write(w, r, err)
		return
	}
	rooms := 1
	if req.Rooms != nil {
		rooms = *req.Rooms
	}
	res, err := h.waitlist.Join(r.Context(), waitlist.JoinRequest{
		RoomTypeID: req.RoomTypeID, CheckIn: req.CheckIn, CheckOut: req.CheckOut, Rooms: rooms,
		GuestID: userFrom(r.Context()),
		Guest:   domain.Guest{Name: req.Guest.Name, Email: req.Guest.Email, Phone: req.Guest.Phone},
	})
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	status := http.StatusCreated
	if res.Existing {
		status = http.StatusOK
	}
	w.Header().Set("Location", "/v1/waitlist/"+res.Entry.ID.String())
	writeJSON(w, status, toWaitlistEntryResponse(res.Entry))
}

// getWaitlistEntry: GET /v1/waitlist/{id}. Another guest's entry is 404.
func (h *handlers) getWaitlistEntry(w http.ResponseWriter, r *http.Request) {
	id, err := waitlistEntryID(r)
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	e, err := h.waitlist.Get(r.Context(), userFrom(r.Context()), id)
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toWaitlistEntryResponse(e))
}

// leaveWaitlist: DELETE /v1/waitlist/{id}. 200 with the entry as it ends up;
// an entry that had ended is returned as it is.
func (h *handlers) leaveWaitlist(w http.ResponseWriter, r *http.Request) {
	id, err := waitlistEntryID(r)
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	e, err := h.waitlist.Leave(r.Context(), userFrom(r.Context()), id)
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toWaitlistEntryResponse(e))
}

func waitlistEntryID(r *http.Request) (uuid.UUID, error) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		return uuid.Nil, domain.Invalid("id", "not a waitlist entry id")
	}
	return id, nil
}

func toWaitlistEntryResponse(e domain.WaitlistEntry) waitlistEntryResponse {
	out := waitlistEntryResponse{
		ID:         e.ID,
		Status:     string(e.Status),
		HotelID:    e.HotelID,
		RoomTypeID: e.RoomTypeID,
		CheckIn:    e.CheckIn,
		CheckOut:   e.CheckOut,
		Rooms:      e.Rooms,
		Guest:      guestDTO{Name: e.Guest.Name, Email: e.Guest.Email, Phone: e.Guest.Phone},
		CreatedAt:  e.CreatedAt,
		UpdatedAt:  e.UpdatedAt,
	}
	if e.OfferedReservationID != uuid.Nil {
		id := e.OfferedReservationID
		out.OfferedReservationID = &id
	}
	return out
}
