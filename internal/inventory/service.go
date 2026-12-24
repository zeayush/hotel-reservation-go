// Package inventory manages the slots (the book's room_type_inventory), fills
// the inventory window, and answers availability questions. It never books:
// that is the booking package's critical section.
package inventory

import (
	"context"
	"fmt"
	"log/slog"
	"slices"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/platform/clock"
	"github.com/zeayush/hotel-reservation-go/internal/platform/logging"
)

// Limits on admin input.
const (
	// MaxSlotRange is the most nights one create-slots call may cover: the
	// inventory window (730) plus one.
	MaxSlotRange = 731
	// MaxInventory is the most rooms of one type on one night.
	MaxInventory = 10_000
	// DefaultWindowDays is the book's two years of bookable dates (F3).
	DefaultWindowDays = 730
)

// GrowFunc is told when a patch added rooms to the nights [from, to) of room
// type rt: the waitlist promoter (§6.6). It runs after the change is
// committed and reports its own errors.
type GrowFunc func(ctx context.Context, rt int64, from, to domain.Date)

// Option configures a Service.
type Option func(*Service)

// WithOnGrow sets the GrowFunc PatchSlot calls when a slot grows.
func WithOnGrow(fn GrowFunc) Option { return func(s *Service) { s.onGrow = fn } }

// WithCache makes Availability read slot counts from c first (§8). Cache
// errors are logged to log and answered from Postgres.
func WithCache(c SlotCache, log *slog.Logger) Option {
	return func(s *Service) { s.cache, s.log = c, log }
}

// Service is the inventory service.
type Service struct {
	store      Store
	clock      clock.Clock
	windowDays int
	onGrow     GrowFunc
	cache      SlotCache    // nil: Postgres only
	log        *slog.Logger // set with cache
}

// New returns a Service whose window job keeps windowDays nights of slots
// ahead of each hotel's today. It panics on a nil dependency or a
// non-positive window: that is a wiring bug.
func New(s Store, c clock.Clock, windowDays int, opts ...Option) *Service {
	if s == nil || c == nil || windowDays <= 0 {
		panic("inventory.New: nil dependency or non-positive window")
	}
	svc := &Service{store: s, clock: c, windowDays: windowDays}
	for _, o := range opts {
		o(svc)
	}
	if svc.log == nil {
		svc.log = slog.New(slog.DiscardHandler)
	}
	return svc
}

// SlotsResult reports what CreateSlots did.
type SlotsResult struct {
	Written []domain.Date
	// Skipped are nights left unchanged because more rooms are already reserved
	// than the new capacity allows.
	Skipped []domain.Date
}

// CreateSlots creates or resizes the slots of room type rt for every night from
// first to last, inclusive (F4). Each slot takes the hotel's overbooking. A
// missing or deleted room type is domain.ErrNotFound.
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
	if _, _, err := s.store.RoomType(ctx, rt); err != nil {
		return SlotsResult{}, fmt.Errorf("create slots: %w", err)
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

// PatchSlot sets one night's total inventory. A total whose capacity is below
// the rooms already reserved is domain.ErrBelowReserved. When the night grew,
// the GrowFunc offers it to the waitlist.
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
	res := PatchResult{Previous: prev, Total: total}
	if res.Grew() && s.onGrow != nil {
		s.onGrow(ctx, rt, night, night.AddDays(1))
	}
	return res, nil
}

// FillWindow creates the slots each hotel is missing for the next windowDays
// nights (F3), sized to the room type's available rooms, and returns how many
// it created. Existing slots are left alone. It is the inventory window job.
func (s *Service) FillWindow(ctx context.Context) (int64, error) {
	n, err := s.store.FillWindow(ctx, s.clock.Now(), s.windowDays)
	if err != nil {
		return 0, fmt.Errorf("inventory window: %w", err)
	}
	return n, nil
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
	// Available is the fewest free rooms on any night of the stay, overbooking
	// included, and 0 if any night has no slot: such a stay can't be booked
	// (NOT_BOOKABLE), so it mustn't look available.
	Available int
	// Bookable reports whether Available covers the requested rooms.
	Bookable bool
	// TotalPricePaise is the stay's price for the requested rooms: the sum of
	// the nightly prices, times the rooms (F7).
	TotalPricePaise int64
	Nights          []NightAvailability
}

// NightAvailability is one night of the stay. Exists is false where no slot
// was created.
type NightAvailability struct {
	Date       domain.Date
	Exists     bool
	Capacity   int // the room count plus the overbooking allowance
	Available  int
	PricePaise int64
}

// Availability returns, for every room type of the hotel, how many rooms are
// free for the nights [checkIn, checkOut) and what the stay costs. It reads
// committed rows without locks; the hold path checks again.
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
	slots, err := s.slots(ctx, hotelID, types, checkIn, checkOut)
	if err != nil {
		return Availability{}, fmt.Errorf("availability: %w", err)
	}
	prices, err := s.store.NightlyPricesForHotel(ctx, hotelID, checkIn, checkOut)
	if err != nil {
		return Availability{}, fmt.Errorf("availability: %w", err)
	}
	return compute(hotelID, checkIn, checkOut, rooms, types, slots, prices), nil
}

// slots reads the stay's slot counts: from the cache if every night is there,
// else from Postgres, filling the cache. The cache can lag (§8): the hold
// path checks Postgres again.
func (s *Service) slots(ctx context.Context, hotelID int64, types []domain.RoomType, checkIn, checkOut domain.Date) ([]domain.Slot, error) {
	if s.cache == nil {
		return s.store.SlotsForHotel(ctx, hotelID, checkIn, checkOut)
	}
	ids := make([]int64, len(types))
	for i, rt := range types {
		ids[i] = rt.ID
	}
	cached, complete, err := s.cache.Slots(ctx, hotelID, ids, checkIn, checkOut)
	switch {
	case err != nil:
		s.log.WarnContext(ctx, "inventory cache unavailable; reading Postgres", logging.Err(err))
	case complete:
		return cached, nil
	}
	slots, err := s.store.SlotsForHotel(ctx, hotelID, checkIn, checkOut)
	if err != nil {
		return nil, err
	}
	if fillErr := s.cache.Fill(ctx, slots); fillErr != nil {
		s.log.WarnContext(ctx, "inventory cache fill failed", logging.Err(fillErr))
	}
	return slots, nil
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

// compute is the pure part of Availability. prices holds each room type's
// nightly prices; a room type missing from it (deleted between the reads)
// prices at its base.
func compute(hotelID int64, checkIn, checkOut domain.Date, rooms int,
	types []domain.RoomType, slots []domain.Slot, prices map[int64][]domain.Rate,
) Availability {
	type key struct {
		rt   int64
		date domain.Date
	}
	byNight := make(map[key]domain.Slot, len(slots))
	for _, sl := range slots {
		byNight[key{sl.RoomTypeID, sl.Date}] = sl
	}
	priceOf := make(map[key]int64)
	for rt, rates := range prices {
		for _, r := range rates {
			priceOf[key{rt, r.Date}] = r.PricePaise
		}
	}
	nights := domain.Nights(checkIn, checkOut)

	out := Availability{HotelID: hotelID, CheckIn: checkIn, CheckOut: checkOut, Rooms: rooms}
	for _, rt := range types {
		a := RoomTypeAvailability{RoomType: rt, Nights: make([]NightAvailability, len(nights))}
		nightly := make([]domain.Rate, len(nights))
		minFree, complete := -1, true
		for i, d := range nights {
			price, ok := priceOf[key{rt.ID, d}]
			if !ok {
				price = rt.PricePaise
			}
			nightly[i] = domain.Rate{Date: d, PricePaise: price}

			sl, ok := byNight[key{rt.ID, d}]
			a.Nights[i] = NightAvailability{
				Date: d, Exists: ok, Capacity: sl.Capacity(), Available: max(sl.Available(), 0), PricePaise: price,
			}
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
		a.TotalPricePaise = domain.StayPrice(nightly, rooms)
		out.RoomTypes = append(out.RoomTypes, a)
	}
	return out
}
