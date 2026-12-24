package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/zeayush/hotel-reservation-go/internal/catalog"
	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

// The book's hotel management (§10, F5, F8): CRUD for hotels, room types and
// rooms. All sit behind requireAdmin. Create is 201, read and replace 200,
// delete 204. Deletes are soft. PUT replaces: a field left out takes its
// default.

// ---- hotels -----------------------------------------------------------------

type hotelRequest struct {
	Name           string            `json:"name"`
	Timezone       string            `json:"timezone"`
	CheckinTime    *domain.TimeOfDay `json:"checkin_time"`
	OverbookingPct *int              `json:"overbooking_pct"`
}

func (r hotelRequest) input() catalog.HotelInput {
	return catalog.HotelInput{
		Name: r.Name, Timezone: r.Timezone, CheckinTime: r.CheckinTime, OverbookingPct: r.OverbookingPct,
	}
}

type hotelResponse struct {
	ID             int64            `json:"id"`
	Name           string           `json:"name"`
	Timezone       string           `json:"timezone"`
	CheckinTime    domain.TimeOfDay `json:"checkin_time"`
	OverbookingPct int              `json:"overbooking_pct"`
	CreatedAt      time.Time        `json:"created_at"`
	UpdatedAt      time.Time        `json:"updated_at"`
}

func toHotelResponse(h domain.Hotel) hotelResponse {
	return hotelResponse{
		ID: h.ID, Name: h.Name, Timezone: h.Timezone, CheckinTime: h.CheckinTime,
		OverbookingPct: h.OverbookingPct, CreatedAt: h.CreatedAt, UpdatedAt: h.UpdatedAt,
	}
}

// createHotel: POST /v1/hotels {name, timezone?, checkin_time?, overbooking_pct?} → 201.
func (h *handlers) createHotel(w http.ResponseWriter, r *http.Request) {
	var req hotelRequest
	if err := decodeStrict(r, &req); err != nil {
		h.errs.write(w, r, err)
		return
	}
	hotel, err := h.catalog.CreateHotel(r.Context(), req.input())
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	w.Header().Set("Location", "/v1/hotels/"+itoa(hotel.ID))
	writeJSON(w, http.StatusCreated, toHotelResponse(hotel))
}

type hotelListResponse struct {
	Hotels []hotelResponse `json:"hotels"`
}

// listHotels: GET /v1/hotels.
func (h *handlers) listHotels(w http.ResponseWriter, r *http.Request) {
	hs, err := h.catalog.Hotels(r.Context())
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, hotelListResponse{Hotels: mapSlice(hs, toHotelResponse)})
}

// getHotel: GET /v1/hotels/{hotelID}.
func (h *handlers) getHotel(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "hotelID")
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	hotel, err := h.catalog.Hotel(r.Context(), id)
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toHotelResponse(hotel))
}

// updateHotel: PUT /v1/hotels/{hotelID}. A new overbooking_pct applies to the
// hotel's slots from today on; 409 BELOW_RESERVED if a night already holds
// more than it allows (F6).
func (h *handlers) updateHotel(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "hotelID")
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	var req hotelRequest
	if err := decodeStrict(r, &req); err != nil {
		h.errs.write(w, r, err)
		return
	}
	hotel, err := h.catalog.UpdateHotel(r.Context(), id, req.input())
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toHotelResponse(hotel))
}

// deleteHotel: DELETE /v1/hotels/{hotelID} → 204. A soft delete: the hotel,
// its room types and rooms disappear from every read and can't be booked.
func (h *handlers) deleteHotel(w http.ResponseWriter, r *http.Request) {
	h.deleteByID(w, r, "hotelID", h.catalog.DeleteHotel)
}

// ---- room types -------------------------------------------------------------

type roomTypeRequest struct {
	Name         string          `json:"name"`
	PricePaise   *int64          `json:"price_paise"`
	RefundPolicy json.RawMessage `json:"refund_policy"`
}

func (req roomTypeRequest) input() (catalog.RoomTypeInput, error) {
	if req.PricePaise == nil {
		return catalog.RoomTypeInput{}, domain.Invalid("price_paise", "is required")
	}
	policy := req.RefundPolicy
	if bytes.Equal(bytes.TrimSpace(policy), []byte("null")) {
		policy = nil // an explicit null takes the default, like an absent field
	}
	return catalog.RoomTypeInput{Name: req.Name, PricePaise: *req.PricePaise, RefundPolicy: policy}, nil
}

type roomTypeResponse struct {
	ID           int64           `json:"id"`
	HotelID      int64           `json:"hotel_id"`
	Name         string          `json:"name"`
	PricePaise   int64           `json:"price_paise"`
	RefundPolicy json.RawMessage `json:"refund_policy"`
	CreatedAt    time.Time       `json:"created_at"`
	UpdatedAt    time.Time       `json:"updated_at"`
}

func toRoomTypeResponse(rt domain.RoomType) roomTypeResponse {
	return roomTypeResponse{
		ID: rt.ID, HotelID: rt.HotelID, Name: rt.Name, PricePaise: rt.PricePaise,
		RefundPolicy: rt.RefundPolicy, CreatedAt: rt.CreatedAt, UpdatedAt: rt.UpdatedAt,
	}
}

// createRoomType: POST /v1/hotels/{hotelID}/room-types
// {name, price_paise, refund_policy?} → 201. An unknown hotel is 404.
func (h *handlers) createRoomType(w http.ResponseWriter, r *http.Request) {
	hotelID, err := pathID(r, "hotelID")
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	var req roomTypeRequest
	if err := decodeStrict(r, &req); err != nil {
		h.errs.write(w, r, err)
		return
	}
	in, err := req.input()
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	rt, err := h.catalog.CreateRoomType(r.Context(), hotelID, in)
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	w.Header().Set("Location", "/v1/room-types/"+itoa(rt.ID))
	writeJSON(w, http.StatusCreated, toRoomTypeResponse(rt))
}

type roomTypeListResponse struct {
	RoomTypes []roomTypeResponse `json:"room_types"`
}

// listRoomTypes: GET /v1/hotels/{hotelID}/room-types.
func (h *handlers) listRoomTypes(w http.ResponseWriter, r *http.Request) {
	hotelID, err := pathID(r, "hotelID")
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	rts, err := h.catalog.RoomTypes(r.Context(), hotelID)
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, roomTypeListResponse{RoomTypes: mapSlice(rts, toRoomTypeResponse)})
}

// getRoomType: GET /v1/room-types/{roomTypeID}.
func (h *handlers) getRoomType(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "roomTypeID")
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	rt, err := h.catalog.RoomType(r.Context(), id)
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toRoomTypeResponse(rt))
}

// updateRoomType: PUT /v1/room-types/{roomTypeID} {name, price_paise,
// refund_policy?}. Existing reservations keep the price they were quoted.
func (h *handlers) updateRoomType(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "roomTypeID")
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	var req roomTypeRequest
	if err := decodeStrict(r, &req); err != nil {
		h.errs.write(w, r, err)
		return
	}
	in, err := req.input()
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	rt, err := h.catalog.UpdateRoomType(r.Context(), id, in)
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toRoomTypeResponse(rt))
}

// deleteRoomType: DELETE /v1/room-types/{roomTypeID} → 204.
func (h *handlers) deleteRoomType(w http.ResponseWriter, r *http.Request) {
	h.deleteByID(w, r, "roomTypeID", h.catalog.DeleteRoomType)
}

// ---- rooms ------------------------------------------------------------------

type roomRequest struct {
	RoomTypeID int64  `json:"room_type_id"`
	Number     string `json:"number"`
	Floor      *int   `json:"floor"`
	Available  *bool  `json:"available"`
}

func (req roomRequest) input() catalog.RoomInput {
	return catalog.RoomInput{RoomTypeID: req.RoomTypeID, Number: req.Number, Floor: req.Floor, Available: req.Available}
}

type roomResponse struct {
	ID         int64     `json:"id"`
	HotelID    int64     `json:"hotel_id"`
	RoomTypeID int64     `json:"room_type_id"`
	Number     string    `json:"number"`
	Floor      *int      `json:"floor"`
	Available  bool      `json:"available"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

func toRoomResponse(rm domain.Room) roomResponse {
	return roomResponse{
		ID: rm.ID, HotelID: rm.HotelID, RoomTypeID: rm.RoomTypeID, Number: rm.Number,
		Floor: rm.Floor, Available: rm.Available, CreatedAt: rm.CreatedAt, UpdatedAt: rm.UpdatedAt,
	}
}

// createRoom: POST /v1/hotels/{hotelID}/rooms {room_type_id, number, floor?,
// available?} → 201. A room type of another hotel is 404; a number already
// used in the hotel is 409 CONFLICT.
func (h *handlers) createRoom(w http.ResponseWriter, r *http.Request) {
	hotelID, err := pathID(r, "hotelID")
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	var req roomRequest
	if err := decodeStrict(r, &req); err != nil {
		h.errs.write(w, r, err)
		return
	}
	rm, err := h.catalog.CreateRoom(r.Context(), hotelID, req.input())
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	w.Header().Set("Location", "/v1/rooms/"+itoa(rm.ID))
	writeJSON(w, http.StatusCreated, toRoomResponse(rm))
}

type roomListResponse struct {
	Rooms []roomResponse `json:"rooms"`
}

// listRooms: GET /v1/hotels/{hotelID}/rooms.
func (h *handlers) listRooms(w http.ResponseWriter, r *http.Request) {
	hotelID, err := pathID(r, "hotelID")
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	rms, err := h.catalog.Rooms(r.Context(), hotelID)
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, roomListResponse{Rooms: mapSlice(rms, toRoomResponse)})
}

// getRoom: GET /v1/rooms/{roomID}.
func (h *handlers) getRoom(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "roomID")
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	rm, err := h.catalog.Room(r.Context(), id)
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toRoomResponse(rm))
}

// updateRoom: PUT /v1/rooms/{roomID}. "available": false marks it under
// maintenance; existing slots don't change (§6.7).
func (h *handlers) updateRoom(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "roomID")
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	var req roomRequest
	if err := decodeStrict(r, &req); err != nil {
		h.errs.write(w, r, err)
		return
	}
	rm, err := h.catalog.UpdateRoom(r.Context(), id, req.input())
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toRoomResponse(rm))
}

// deleteRoom: DELETE /v1/rooms/{roomID} → 204.
func (h *handlers) deleteRoom(w http.ResponseWriter, r *http.Request) {
	h.deleteByID(w, r, "roomID", h.catalog.DeleteRoom)
}

// ---- helpers ----------------------------------------------------------------

// deleteByID parses the path ID, calls del, and answers 204.
func (h *handlers) deleteByID(w http.ResponseWriter, r *http.Request, name string, del func(ctx context.Context, id int64) error) {
	id, err := pathID(r, name)
	if err != nil {
		h.errs.write(w, r, err)
		return
	}
	if err := del(r.Context(), id); err != nil {
		h.errs.write(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// mapSlice converts every element; an empty input gives [] in JSON, not null.
func mapSlice[T, U any](in []T, fn func(T) U) []U {
	out := make([]U, len(in))
	for i, v := range in {
		out[i] = fn(v)
	}
	return out
}
