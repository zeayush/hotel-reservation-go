package httpapi

import (
	"net/http"
	"strconv"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

// Admin routes for rates (F7) and slots (F4). All sit behind requireAdmin.
// Ranges are inclusive: {from, to} covers every night from from to to.

type setRatesRequest struct {
	From       domain.Date `json:"from"`
	To         domain.Date `json:"to"`
	PricePaise *int64      `json:"price_paise"`
}

type setRatesResponse struct {
	RoomTypeID int64       `json:"room_type_id"`
	From       domain.Date `json:"from"`
	To         domain.Date `json:"to"`
	PricePaise int64       `json:"price_paise"`
	Written    int64       `json:"written"`
}

// setRates: PUT /v1/room-types/{roomTypeID}/rates {from, to, price_paise} →
// 200. Existing reservations keep the price they were quoted.
func (h *handlers) setRates(w http.ResponseWriter, r *http.Request) {
	rtID, err := pathID(r, "roomTypeID")
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	var req setRatesRequest
	if err := decodeStrict(r, &req); err != nil {
		h.errs.write(w, r, err)
		return
	}
	if req.PricePaise == nil {
		h.errs.write(w, r, domain.Invalid("price_paise", "is required"))
		return
	}
	n, err := h.rates.SetRates(r.Context(), rtID, req.From, req.To, *req.PricePaise)
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, setRatesResponse{
		RoomTypeID: rtID, From: req.From, To: req.To, PricePaise: *req.PricePaise, Written: n,
	})
}

type rateDTO struct {
	Date       domain.Date `json:"date"`
	PricePaise int64       `json:"price_paise"`
}

type ratesResponse struct {
	RoomTypeID int64     `json:"room_type_id"`
	Rates      []rateDTO `json:"rates"`
}

// getRates: GET /v1/room-types/{roomTypeID}/rates?from=&to= → the price of
// each night: its own rate, or the base price.
func (h *handlers) getRates(w http.ResponseWriter, r *http.Request) {
	rtID, err := pathID(r, "roomTypeID")
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	q := r.URL.Query()
	from, err := queryDate(q.Get("from"), "from")
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	to, err := queryDate(q.Get("to"), "to")
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	rates, err := h.rates.Rates(r.Context(), rtID, from, to)
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, ratesResponse{
		RoomTypeID: rtID,
		Rates: mapSlice(rates, func(rt domain.Rate) rateDTO {
			return rateDTO{Date: rt.Date, PricePaise: rt.PricePaise}
		}),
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
// {from, to, total_inventory} → 200. Each slot takes the hotel's overbooking.
// Nights where more rooms are already reserved than the new capacity allows
// are left unchanged and listed in "skipped". An unknown room type is 404.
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
// → 200. 404 if the slot doesn't exist; 409 BELOW_RESERVED if the new
// capacity is below the rooms already reserved.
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

func itoa(id int64) string { return strconv.FormatInt(id, 10) }
