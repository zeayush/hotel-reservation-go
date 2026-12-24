// Package inventory manages hotels, room types and their slots, and answers
// availability questions. It never books: that is the booking package's
// critical section.
package inventory

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

// Limits on admin input.
const (
	// MaxSlotRange is the most nights one create-slots call may cover.
	MaxSlotRange = 366
	// MaxInventory is the most rooms of one type on one night.
	MaxInventory = 10_000
)

// Defaults for a new hotel and room type (PLAN.md §3).
const (
	DefaultTimezone     = "Asia/Kolkata"
	DefaultCheckinHour  = 14
	DefaultRefundPolicy = `{"name":"full"}`
)

// Service is the inventory service.
type Service struct {
	store Store
}

// New returns a Service. It panics on a nil store: that is a wiring bug.
func New(s Store) *Service {
	if s == nil {
		panic("inventory.New: nil store")
	}
	return &Service{store: s}
}

// NewHotel is the input of CreateHotel. Zero Timezone and CheckinTime take the
// defaults.
type NewHotel struct {
	Name        string
	Timezone    string
	CheckinTime *domain.TimeOfDay
}

// CreateHotel validates and stores a hotel.
func (s *Service) CreateHotel(ctx context.Context, in NewHotel) (domain.Hotel, error) {
	h := domain.Hotel{
		Name:        strings.TrimSpace(in.Name),
		Timezone:    strings.TrimSpace(in.Timezone),
		CheckinTime: domain.TimeOfDay{Hour: DefaultCheckinHour},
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
	created, err := s.store.CreateHotel(ctx, h)
	if err != nil {
		return domain.Hotel{}, fmt.Errorf("create hotel: %w", err)
	}
	return created, nil
}

// NewRoomType is the input of CreateRoomType. A nil RefundPolicy takes the
// default ({"name":"full"}).
type NewRoomType struct {
	HotelID      int64
	Name         string
	PricePaise   int64
	RefundPolicy json.RawMessage
}

// CreateRoomType validates and stores a room type. A missing hotel is
// domain.ErrNotFound.
func (s *Service) CreateRoomType(ctx context.Context, in NewRoomType) (domain.RoomType, error) {
	rt := domain.RoomType{
		HotelID:      in.HotelID,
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
	created, err := s.store.CreateRoomType(ctx, rt)
	if err != nil {
		return domain.RoomType{}, fmt.Errorf("create room type: %w", err)
	}
	return created, nil
}

// checkPolicyShape accepts {"name": "<non-empty>", "params": {...}?}.
//
// TODO(refund/policy.go, Day 5): build the policy through the registry here,
// so an unknown name or bad params is a 400 now, not a 500 at cancel time.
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

// SlotsResult reports what CreateSlots did.
type SlotsResult struct {
	Written []domain.Date
	// Skipped are nights left unchanged because more rooms are already reserved
	// than the requested total.
	Skipped []domain.Date
}

// CreateSlots creates or resizes the slots of room type rt for every night from
// first to last, inclusive.
//
// TODO(lock/redis.go, Day 2): take the slot locks for the range, in chunks of
// 31 nights, so a resize can't interleave with a booking's read and write. The
// version bump already makes such a booking conflict and retry; the lock
// spares it the retry.
func (s *Service) CreateSlots(ctx context.Context, rt int64, first, last domain.Date, total int) (SlotsResult, error) {
	if first.IsZero() || last.IsZero() {
		return SlotsResult{}, domain.Invalid("from", "from and to are required")
	}
	if last.Before(first) {
		return SlotsResult{}, domain.Invalid("to", "must not be before from")
	}
	if n := first.DaysUntil(last) + 1; n > MaxSlotRange {
		return SlotsResult{}, domain.Invalid("to", "at most %d nights per call, got %d", MaxSlotRange, n)
	}
	if total < 0 || total > MaxInventory {
		return SlotsResult{}, domain.Invalid("total_inventory", "want 0..%d, got %d", MaxInventory, total)
	}
	written, err := s.store.UpsertSlots(ctx, rt, first, last, total)
	if err != nil {
		return SlotsResult{}, fmt.Errorf("create slots: %w", err)
	}
	res := SlotsResult{Written: written}
	for d := first; !d.After(last); d = d.AddDays(1) {
		if !slices.Contains(written, d) {
			res.Skipped = append(res.Skipped, d)
		}
	}
	return res, nil
}

// PatchResult reports what PatchSlot did.
type PatchResult struct {
	Previous int
	Total    int
}

// Grew reports whether the patch added rooms, which is when the waitlist
// should be offered them.
func (p PatchResult) Grew() bool { return p.Total > p.Previous }

// PatchSlot sets one night's total inventory. A total below the rooms already
// reserved is domain.ErrBelowReserved.
//
// TODO(outbox/handlers.go, Day 5): when the result Grew, emit
// inventory.released in the same transaction, so the waitlist runs (PLAN.md §10).
func (s *Service) PatchSlot(ctx context.Context, rt int64, night domain.Date, total int) (PatchResult, error) {
	if night.IsZero() {
		return PatchResult{}, domain.Invalid("date", "is required")
	}
	if total < 0 || total > MaxInventory {
		return PatchResult{}, domain.Invalid("total_inventory", "want 0..%d, got %d", MaxInventory, total)
	}
	prev, err := s.store.PatchSlot(ctx, rt, night, total)
	if err != nil {
		return PatchResult{}, fmt.Errorf("patch slot: %w", err)
	}
	return PatchResult{Previous: prev, Total: total}, nil
}

// Availability is the answer for one hotel and stay.
type Availability struct {
	HotelID   int64
	CheckIn   domain.Date
	CheckOut  domain.Date
	Rooms     int
	RoomTypes []RoomTypeAvailability
}

// RoomTypeAvailability is one room type's availability for the stay.
type RoomTypeAvailability struct {
	RoomType domain.RoomType
	// Available is the fewest free rooms on any night of the stay, and 0 if any
	// night has no slot: such a stay can't be booked (NOT_BOOKABLE), so it
	// mustn't look available.
	Available int
	// Bookable reports whether Available covers the requested rooms.
	Bookable        bool
	TotalPricePaise int64
	Nights          []NightAvailability
}

// NightAvailability is one night of the stay. Exists is false where no slot
// was created.
type NightAvailability struct {
	Date      domain.Date
	Exists    bool
	Available int
}

// Availability returns, for every room type of the hotel, how many rooms are
// free for the nights [checkIn, checkOut). It reads committed rows without
// locks; the hold path checks again.
func (s *Service) Availability(ctx context.Context, hotelID int64, checkIn, checkOut domain.Date, rooms int) (Availability, error) {
	if err := validateStay(checkIn, checkOut, rooms); err != nil {
		return Availability{}, err
	}
	if _, err := s.store.Hotel(ctx, hotelID); err != nil {
		return Availability{}, fmt.Errorf("availability: %w", err)
	}
	types, err := s.store.RoomTypesForHotel(ctx, hotelID)
	if err != nil {
		return Availability{}, fmt.Errorf("availability: %w", err)
	}
	slots, err := s.store.SlotsForHotel(ctx, hotelID, checkIn, checkOut)
	if err != nil {
		return Availability{}, fmt.Errorf("availability: %w", err)
	}
	return compute(hotelID, checkIn, checkOut, rooms, types, slots), nil
}

func validateStay(checkIn, checkOut domain.Date, rooms int) error {
	switch {
	case checkIn.IsZero():
		return domain.Invalid("check_in", "is required")
	case checkOut.IsZero():
		return domain.Invalid("check_out", "is required")
	case !checkOut.After(checkIn):
		return domain.Invalid("check_out", "must be after check_in")
	case checkIn.DaysUntil(checkOut) > domain.MaxNights:
		return domain.Invalid("check_out", "at most %d nights", domain.MaxNights)
	case rooms < domain.MinRooms || rooms > domain.MaxRooms:
		return domain.Invalid("rooms", "want %d..%d, got %d", domain.MinRooms, domain.MaxRooms, rooms)
	}
	return nil
}

// compute is the pure part of Availability.
func compute(hotelID int64, checkIn, checkOut domain.Date, rooms int, types []domain.RoomType, slots []domain.Slot) Availability {
	type key struct {
		rt   int64
		date domain.Date
	}
	byNight := make(map[key]domain.Slot, len(slots))
	for _, sl := range slots {
		byNight[key{sl.RoomTypeID, sl.Date}] = sl
	}
	nights := domain.Nights(checkIn, checkOut)

	out := Availability{HotelID: hotelID, CheckIn: checkIn, CheckOut: checkOut, Rooms: rooms}
	for _, rt := range types {
		a := RoomTypeAvailability{
			RoomType:        rt,
			TotalPricePaise: domain.StayPrice(rt.PricePaise, len(nights), rooms),
			Nights:          make([]NightAvailability, len(nights)),
		}
		minFree, complete := -1, true
		for i, d := range nights {
			sl, ok := byNight[key{rt.ID, d}]
			a.Nights[i] = NightAvailability{Date: d, Exists: ok, Available: max(sl.Available(), 0)}
			if !ok {
				complete = false
				continue
			}
			if minFree < 0 || sl.Available() < minFree {
				minFree = sl.Available()
			}
		}
		if complete && minFree > 0 {
			a.Available = minFree
		}
		a.Bookable = a.Available >= rooms
		out.RoomTypes = append(out.RoomTypes, a)
	}
	return out
}
