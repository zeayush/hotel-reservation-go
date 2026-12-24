package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/inventory"
)

// Admin routes (PLAN.md §11). All sit behind requireAdmin.

type createHotelRequest struct {
	Name        string            `json:"name"`
	Timezone    string            `json:"timezone"`
	CheckinTime *domain.TimeOfDay `json:"checkin_time"`
}

type hotelResponse struct {
	ID          int64            `json:"id"`
	Name        string           `json:"name"`
	Timezone    string           `json:"timezone"`
	CheckinTime domain.TimeOfDay `json:"checkin_time"`
	CreatedAt   time.Time        `json:"created_at"`
}

// createHotel: POST /v1/hotels {name, timezone?, checkin_time?} → 201.
func (h *handlers) createHotel(w http.ResponseWriter, r *http.Request) {
	var req createHotelRequest
	if err := decodeStrict(r, &req); err != nil {
		h.errs.write(w, r, err)
		return
	}
	hotel, err := h.inv.CreateHotel(r.Context(), inventory.NewHotel{
		Name:        req.Name,
		Timezone:    req.Timezone,
		CheckinTime: req.CheckinTime,
	})
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, hotelResponse{
		ID:          hotel.ID,
		Name:        hotel.Name,
		Timezone:    hotel.Timezone,
		CheckinTime: hotel.CheckinTime,
		CreatedAt:   hotel.CreatedAt,
	})
}

type createRoomTypeRequest struct {
	Name         string          `json:"name"`
	PricePaise   *int64          `json:"price_paise"`
	RefundPolicy json.RawMessage `json:"refund_policy"`
}

type roomTypeResponse struct {
	ID           int64           `json:"id"`
	HotelID      int64           `json:"hotel_id"`
	Name         string          `json:"name"`
	PricePaise   int64           `json:"price_paise"`
	RefundPolicy json.RawMessage `json:"refund_policy"`
	CreatedAt    time.Time       `json:"created_at"`
}

// createRoomType: POST /v1/hotels/{hotelID}/room-types
// {name, price_paise, refund_policy?} → 201. An unknown hotel is 404.
func (h *handlers) createRoomType(w http.ResponseWriter, r *http.Request) {
	hotelID, err := pathID(r, "hotelID")
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	var req createRoomTypeRequest
	if err := decodeStrict(r, &req); err != nil {
		h.errs.write(w, r, err)
		return
	}
	if req.PricePaise == nil {
		h.errs.write(w, r, domain.Invalid("price_paise", "is required"))
		return
	}
	policy := req.RefundPolicy
	if bytes.Equal(bytes.TrimSpace(policy), []byte("null")) {
		policy = nil // an explicit null takes the default, like an absent field
	}
	rt, err := h.inv.CreateRoomType(r.Context(), inventory.NewRoomType{
		HotelID:      hotelID,
		Name:         req.Name,
		PricePaise:   *req.PricePaise,
		RefundPolicy: policy,
	})
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, roomTypeResponse{
		ID:           rt.ID,
		HotelID:      rt.HotelID,
		Name:         rt.Name,
		PricePaise:   rt.PricePaise,
		RefundPolicy: rt.RefundPolicy,
		CreatedAt:    rt.CreatedAt,
	})
}

type createSlotsRequest struct {
	From           domain.Date `json:"from"`
	To             domain.Date `json:"to"`
	TotalInventory *int        `json:"total_inventory"`
}

type createSlotsResponse struct {
	RoomTypeID     int64         `json:"room_type_id"`
	From           domain.Date   `json:"from"`
	To             domain.Date   `json:"to"`
	TotalInventory int           `json:"total_inventory"`
	Written        int           `json:"written"`
	Skipped        []domain.Date `json:"skipped"`
}

// createSlots: POST /v1/room-types/{roomTypeID}/slots
// {from, to, total_inventory} → 200. from and to are inclusive. Nights where
// more rooms are already reserved than total_inventory are left unchanged and
// listed in "skipped". An unknown room type is 404.
func (h *handlers) createSlots(w http.ResponseWriter, r *http.Request) {
	rtID, err := pathID(r, "roomTypeID")
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	var req createSlotsRequest
	if err := decodeStrict(r, &req); err != nil {
		h.errs.write(w, r, err)
		return
	}
	if req.TotalInventory == nil {
		h.errs.write(w, r, domain.Invalid("total_inventory", "is required"))
		return
	}
	res, err := h.inv.CreateSlots(r.Context(), rtID, req.From, req.To, *req.TotalInventory)
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	skipped := res.Skipped
	if skipped == nil {
		skipped = []domain.Date{} // [] rather than null
	}
	writeJSON(w, http.StatusOK, createSlotsResponse{
		RoomTypeID:     rtID,
		From:           req.From,
		To:             req.To,
		TotalInventory: *req.TotalInventory,
		Written:        len(res.Written),
		Skipped:        skipped,
	})
}

type patchSlotRequest struct {
	TotalInventory *int `json:"total_inventory"`
}

type patchSlotResponse struct {
	RoomTypeID             int64       `json:"room_type_id"`
	Date                   domain.Date `json:"date"`
	TotalInventory         int         `json:"total_inventory"`
	PreviousTotalInventory int         `json:"previous_total_inventory"`
}

// patchSlot: PATCH /v1/room-types/{roomTypeID}/slots/{date} {total_inventory}
// → 200. 404 if the slot doesn't exist; 409 BELOW_RESERVED if the new total is
// below the rooms already reserved.
func (h *handlers) patchSlot(w http.ResponseWriter, r *http.Request) {
	rtID, err := pathID(r, "roomTypeID")
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	night, err := domain.ParseDate(r.PathValue("date"))
	if err != nil {
		h.errs.write(w, r, domain.Invalid("date", "want YYYY-MM-DD"))
		return
	}
	var req patchSlotRequest
	if err := decodeStrict(r, &req); err != nil {
		h.errs.write(w, r, err)
		return
	}
	if req.TotalInventory == nil {
		h.errs.write(w, r, domain.Invalid("total_inventory", "is required"))
		return
	}
	res, err := h.inv.PatchSlot(r.Context(), rtID, night, *req.TotalInventory)
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, patchSlotResponse{
		RoomTypeID:             rtID,
		Date:                   night,
		TotalInventory:         res.Total,
		PreviousTotalInventory: res.Previous,
	})
}

// pathID parses a positive integer path value.
func pathID(r *http.Request, name string) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue(name), 10, 64)
	if err != nil || id <= 0 {
		return 0, domain.Invalid(name, "must be a positive integer")
	}
	return id, nil
}
