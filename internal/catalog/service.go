// Package catalog manages hotels, room types and rooms: the book's Hotel
// service and Hotel management (F5, F8). Deletes are soft: a deleted hotel,
// room type or room disappears from every read and can't be booked, and the
// reservations made against it are unchanged.
package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/platform/clock"
)

// Defaults for a new hotel and room type.
const (
	DefaultTimezone     = "Asia/Kolkata"
	DefaultCheckinHour  = 14
	DefaultRefundPolicy = `{"name":"full"}`
	// MaxRoomNumber is the longest room number accepted, in bytes.
	MaxRoomNumber = 16
)

// Service is the catalog service.
type Service struct {
	store Store
	clock clock.Clock
}

// New returns a Service. It panics on a nil dependency: that is a wiring bug.
func New(s Store, c clock.Clock) *Service {
	if s == nil || c == nil {
		panic("catalog.New: nil dependency")
	}
	return &Service{store: s, clock: c}
}

// ---- hotels -----------------------------------------------------------------

// HotelInput is the body of a hotel create or replace. Nil fields take the
// defaults, so a PUT that leaves one out resets it.
type HotelInput struct {
	Name           string
	Timezone       string
	CheckinTime    *domain.TimeOfDay
	OverbookingPct *int
}

func (in HotelInput) hotel() (domain.Hotel, error) {
	h := domain.Hotel{
		Name:           strings.TrimSpace(in.Name),
		Timezone:       strings.TrimSpace(in.Timezone),
		CheckinTime:    domain.TimeOfDay{Hour: DefaultCheckinHour},
		OverbookingPct: domain.DefaultOverbookingPct,
	}
	if h.Name == "" {
		return domain.Hotel{}, domain.Invalid("name", "is required")
	}
	if h.Timezone == "" {
		h.Timezone = DefaultTimezone
	}
	// time.LoadLocation accepts "Local" and treats "" as UTC; neither is a
	// hotel's timezone.
	if _, err := time.LoadLocation(h.Timezone); err != nil || h.Timezone == "Local" {
		return domain.Hotel{}, domain.Invalid("timezone", "unknown IANA timezone %q", h.Timezone)
	}
	if in.CheckinTime != nil {
		h.CheckinTime = *in.CheckinTime
	}
	if in.OverbookingPct != nil {
		h.OverbookingPct = *in.OverbookingPct
	}
	if h.OverbookingPct < 0 || h.OverbookingPct > domain.MaxOverbookingPct {
		return domain.Hotel{}, domain.Invalid("overbooking_pct", "want 0..%d, got %d", domain.MaxOverbookingPct, h.OverbookingPct)
	}
	return h, nil
}

// CreateHotel validates and stores a hotel.
func (s *Service) CreateHotel(ctx context.Context, in HotelInput) (domain.Hotel, error) {
	h, err := in.hotel()
	if err != nil {
		return domain.Hotel{}, err
	}
	created, err := s.store.CreateHotel(ctx, h)
	if err != nil {
		return domain.Hotel{}, fmt.Errorf("create hotel: %w", err)
	}
	return created, nil
}

// Hotel returns hotel id, or domain.ErrNotFound.
func (s *Service) Hotel(ctx context.Context, id int64) (domain.Hotel, error) {
	h, err := s.store.Hotel(ctx, id)
	if err != nil {
		return domain.Hotel{}, fmt.Errorf("get hotel: %w", err)
	}
	return h, nil
}

// Hotels returns every hotel.
func (s *Service) Hotels(ctx context.Context) ([]domain.Hotel, error) {
	hs, err := s.store.Hotels(ctx)
	if err != nil {
		return nil, fmt.Errorf("list hotels: %w", err)
	}
	return hs, nil
}

// UpdateHotel replaces the hotel's fields. A new overbooking applies to its
// slots from today (in the hotel's timezone) on, and fails with
// domain.ErrBelowReserved if a night already holds more than it allows (F6).
func (s *Service) UpdateHotel(ctx context.Context, id int64, in HotelInput) (domain.Hotel, error) {
	h, err := in.hotel()
	if err != nil {
		return domain.Hotel{}, err
	}
	h.ID = id
	loc, err := h.Location()
	if err != nil {
		return domain.Hotel{}, fmt.Errorf("update hotel: %w", err)
	}
	updated, err := s.store.UpdateHotel(ctx, h, domain.DateOf(s.clock.Now(), loc))
	if err != nil {
		return domain.Hotel{}, fmt.Errorf("update hotel: %w", err)
	}
	return updated, nil
}

// DeleteHotel soft-deletes the hotel, and with it its room types and rooms.
func (s *Service) DeleteHotel(ctx context.Context, id int64) error {
	if err := s.store.DeleteHotel(ctx, id); err != nil {
		return fmt.Errorf("delete hotel: %w", err)
	}
	return nil
}

// ---- room types -------------------------------------------------------------

// RoomTypeInput is the body of a room type create or replace. A nil
// RefundPolicy takes the default ({"name":"full"}).
type RoomTypeInput struct {
	Name         string
	PricePaise   int64
	RefundPolicy json.RawMessage
}

func (in RoomTypeInput) roomType() (domain.RoomType, error) {
	rt := domain.RoomType{
		Name:         strings.TrimSpace(in.Name),
		PricePaise:   in.PricePaise,
		RefundPolicy: in.RefundPolicy,
	}
	if rt.Name == "" {
		return domain.RoomType{}, domain.Invalid("name", "is required")
	}
	if rt.PricePaise < 0 {
		return domain.RoomType{}, domain.Invalid("price_paise", "must not be negative")
	}
	if len(rt.RefundPolicy) == 0 {
		rt.RefundPolicy = json.RawMessage(DefaultRefundPolicy)
	}
	if err := checkPolicyShape(rt.RefundPolicy); err != nil {
		return domain.RoomType{}, err
	}
	return rt, nil
}

// checkPolicyShape accepts {"name": "<non-empty>", "params": {...}?}.
//
// TODO(refund, Day 5): build the policy through the registry here, so an
// unknown name or bad params is a 400 now, not a 500 at cancel time.
func checkPolicyShape(raw json.RawMessage) error {
	var spec struct {
		Name   string          `json:"name"`
		Params json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		return domain.Invalid("refund_policy", "must be an object like {\"name\":\"full\"}")
	}
	if strings.TrimSpace(spec.Name) == "" {
		return domain.Invalid("refund_policy.name", "is required")
	}
	return nil
}

// CreateRoomType validates and stores a room type in hotel hotelID. A missing
// or deleted hotel is domain.ErrNotFound.
func (s *Service) CreateRoomType(ctx context.Context, hotelID int64, in RoomTypeInput) (domain.RoomType, error) {
	rt, err := in.roomType()
	if err != nil {
		return domain.RoomType{}, err
	}
	rt.HotelID = hotelID
	created, err := s.store.CreateRoomType(ctx, rt)
	if err != nil {
		return domain.RoomType{}, fmt.Errorf("create room type: %w", err)
	}
	return created, nil
}

// RoomType returns room type id, or domain.ErrNotFound.
func (s *Service) RoomType(ctx context.Context, id int64) (domain.RoomType, error) {
	rt, _, err := s.store.RoomType(ctx, id)
	if err != nil {
		return domain.RoomType{}, fmt.Errorf("get room type: %w", err)
	}
	return rt, nil
}

// RoomTypes returns the hotel's room types. A missing hotel is
// domain.ErrNotFound, not an empty list.
func (s *Service) RoomTypes(ctx context.Context, hotelID int64) ([]domain.RoomType, error) {
	if _, err := s.store.Hotel(ctx, hotelID); err != nil {
		return nil, fmt.Errorf("list room types: %w", err)
	}
	rts, err := s.store.RoomTypesForHotel(ctx, hotelID)
	if err != nil {
		return nil, fmt.Errorf("list room types: %w", err)
	}
	return rts, nil
}

// UpdateRoomType replaces the room type's name, base price and refund policy.
// Existing reservations keep the price they were quoted; the refund policy is
// read at cancel time, so a change applies to them.
func (s *Service) UpdateRoomType(ctx context.Context, id int64, in RoomTypeInput) (domain.RoomType, error) {
	rt, err := in.roomType()
	if err != nil {
		return domain.RoomType{}, err
	}
	rt.ID = id
	updated, err := s.store.UpdateRoomType(ctx, rt)
	if err != nil {
		return domain.RoomType{}, fmt.Errorf("update room type: %w", err)
	}
	return updated, nil
}

// DeleteRoomType soft-deletes the room type.
func (s *Service) DeleteRoomType(ctx context.Context, id int64) error {
	if err := s.store.DeleteRoomType(ctx, id); err != nil {
		return fmt.Errorf("delete room type: %w", err)
	}
	return nil
}

// ---- rooms ------------------------------------------------------------------

// RoomInput is the body of a room create or replace. A nil Available means
// available.
type RoomInput struct {
	RoomTypeID int64
	Number     string
	Floor      *int
	Available  *bool
}

func (in RoomInput) room() (domain.Room, error) {
	r := domain.Room{
		RoomTypeID: in.RoomTypeID,
		Number:     strings.TrimSpace(in.Number),
		Floor:      in.Floor,
		Available:  in.Available == nil || *in.Available,
	}
	switch {
	case r.RoomTypeID <= 0:
		return domain.Room{}, domain.Invalid("room_type_id", "is required")
	case r.Number == "":
		return domain.Room{}, domain.Invalid("number", "is required")
	case len(r.Number) > MaxRoomNumber:
		return domain.Room{}, domain.Invalid("number", "at most %d characters", MaxRoomNumber)
	}
	return r, nil
}

// CreateRoom adds a room to hotel hotelID. The room type must belong to the
// hotel (domain.ErrNotFound otherwise); a number already used in the hotel is
// domain.ErrConflict. Existing slots don't change: the window job counts rooms
// for the nights it creates (§6.7).
func (s *Service) CreateRoom(ctx context.Context, hotelID int64, in RoomInput) (domain.Room, error) {
	r, err := in.room()
	if err != nil {
		return domain.Room{}, err
	}
	r.HotelID = hotelID
	created, err := s.store.CreateRoom(ctx, r)
	if err != nil {
		return domain.Room{}, fmt.Errorf("create room: %w", err)
	}
	return created, nil
}

// Room returns room id, or domain.ErrNotFound.
func (s *Service) Room(ctx context.Context, id int64) (domain.Room, error) {
	r, err := s.store.Room(ctx, id)
	if err != nil {
		return domain.Room{}, fmt.Errorf("get room: %w", err)
	}
	return r, nil
}

// Rooms returns the hotel's rooms. A missing hotel is domain.ErrNotFound.
func (s *Service) Rooms(ctx context.Context, hotelID int64) ([]domain.Room, error) {
	if _, err := s.store.Hotel(ctx, hotelID); err != nil {
		return nil, fmt.Errorf("list rooms: %w", err)
	}
	rs, err := s.store.RoomsForHotel(ctx, hotelID)
	if err != nil {
		return nil, fmt.Errorf("list rooms: %w", err)
	}
	return rs, nil
}

// UpdateRoom replaces the room's type, number, floor and availability. The
// room stays in its hotel.
func (s *Service) UpdateRoom(ctx context.Context, id int64, in RoomInput) (domain.Room, error) {
	r, err := in.room()
	if err != nil {
		return domain.Room{}, err
	}
	r.ID = id
	updated, err := s.store.UpdateRoom(ctx, r)
	if err != nil {
		return domain.Room{}, fmt.Errorf("update room: %w", err)
	}
	return updated, nil
}

// DeleteRoom soft-deletes the room.
func (s *Service) DeleteRoom(ctx context.Context, id int64) error {
	if err := s.store.DeleteRoom(ctx, id); err != nil {
		return fmt.Errorf("delete room: %w", err)
	}
	return nil
}
