package httpapi

import (
	"net/http"
	"strconv"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/inventory"
)

type availabilityResponse struct {
	HotelID   int64                  `json:"hotel_id"`
	CheckIn   domain.Date            `json:"check_in"`
	CheckOut  domain.Date            `json:"check_out"`
	Rooms     int                    `json:"rooms"`
	RoomTypes []roomTypeAvailability `json:"room_types"`
}

type roomTypeAvailability struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	// PricePaise is the base rate; each night shows its own price.
	PricePaise int64 `json:"price_paise"`
	// Available is the fewest free rooms on any night, overbooking included;
	// 0 if any night has no slot.
	Available       int                 `json:"available"`
	Bookable        bool                `json:"bookable"`
	TotalPricePaise int64               `json:"total_price_paise"`
	Nights          []nightAvailability `json:"nights"`
}

type nightAvailability struct {
	Date domain.Date `json:"date"`
	// Capacity is the room count plus the overbooking allowance (F6).
	Capacity   int   `json:"capacity"`
	Available  int   `json:"available"`
	PricePaise int64 `json:"price_paise"` // the night's rate, or the base (F7)
	// Exists is false where no slot was created: the stay is NOT_BOOKABLE.
	Exists bool `json:"exists"`
}

// availability: GET /v1/hotels/{hotelID}/availability?check_in=&check_out=&rooms=1
// (§10). It reads committed rows without locks; the hold path checks
// again, so this answer is advisory.
func (h *handlers) availability(w http.ResponseWriter, r *http.Request) {
	hotelID, err := pathID(r, "hotelID")
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	q := r.URL.Query()
	checkIn, err := queryDate(q.Get("check_in"), "check_in")
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	checkOut, err := queryDate(q.Get("check_out"), "check_out")
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	rooms := 1
	if s := q.Get("rooms"); s != "" {
		if rooms, err = strconv.Atoi(s); err != nil {
			h.errs.write(w, r, domain.Invalid("rooms", "must be an integer"))
			return
		}
	}

	a, err := h.inv.Availability(r.Context(), hotelID, checkIn, checkOut, rooms)
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toAvailabilityResponse(a))
}

// queryDate parses an optional YYYY-MM-DD query value; empty stays the zero
// Date, which the service reports as "is required".
func queryDate(s, field string) (domain.Date, error) {
	if s == "" {
		return domain.Date{}, nil
	}
	d, err := domain.ParseDate(s)
	if err != nil {
		return domain.Date{}, domain.Invalid(field, "want YYYY-MM-DD, got %q", s)
	}
	return d, nil
}

func toAvailabilityResponse(a inventory.Availability) availabilityResponse {
	out := availabilityResponse{
		HotelID:   a.HotelID,
		CheckIn:   a.CheckIn,
		CheckOut:  a.CheckOut,
		Rooms:     a.Rooms,
		RoomTypes: make([]roomTypeAvailability, 0, len(a.RoomTypes)),
	}
	for _, rta := range a.RoomTypes {
		nights := make([]nightAvailability, len(rta.Nights))
		for i, n := range rta.Nights {
			nights[i] = nightAvailability{
				Date: n.Date, Capacity: n.Capacity, Available: n.Available, PricePaise: n.PricePaise, Exists: n.Exists,
			}
		}
		out.RoomTypes = append(out.RoomTypes, roomTypeAvailability{
			ID:              rta.RoomType.ID,
			Name:            rta.RoomType.Name,
			PricePaise:      rta.RoomType.PricePaise,
			Available:       rta.Available,
			Bookable:        rta.Bookable,
			TotalPricePaise: rta.TotalPricePaise,
			Nights:          nights,
		})
	}
	return out
}
