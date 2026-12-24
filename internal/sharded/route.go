package sharded

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/google/uuid"

	"github.com/zeayush/hotel-reservation-go/internal/booking"
	"github.com/zeayush/hotel-reservation-go/internal/catalog"
	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/inventory"
	"github.com/zeayush/hotel-reservation-go/internal/store/shard"
	"github.com/zeayush/hotel-reservation-go/internal/waitlist"
)

// Set is the shards behind the handlers' ports: Catalog, Rates, Inventory,
// Booking and Waitlist implement httpapi's interfaces of the same names.
type Set struct {
	r *shard.Router[*Shard]

	Catalog   Catalog
	Rates     Rates
	Inventory Inventory
	Booking   Booking
	Waitlist  Waitlist
}

// New returns the Set over shards, in shard order.
func New(shards []*Shard) *Set {
	r := shard.New(shards)
	return &Set{
		r: r, Catalog: Catalog{r}, Rates: Rates{r}, Inventory: Inventory{r}, Booking: Booking{r}, Waitlist: Waitlist{r},
	}
}

// Shards is every shard, in order: for the jobs and the health check.
func (s *Set) Shards() []*Shard { return s.r.All() }

// each runs fn on every shard in parallel and returns the results in shard
// order, or the errors joined.
func each[T any](ctx context.Context, r *shard.Router[*Shard], fn func(context.Context, *Shard) (T, error)) ([]T, error) {
	shards := r.All()
	if len(shards) == 1 {
		v, err := fn(ctx, shards[0])
		return []T{v}, err
	}
	out := make([]T, len(shards))
	errs := make([]error, len(shards))
	var wg sync.WaitGroup
	for i, sh := range shards {
		wg.Go(func() { out[i], errs[i] = fn(ctx, sh) })
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return out, nil
}

// Catalog routes the hotel, room type and room admin calls.
type Catalog struct{ r *shard.Router[*Shard] }

// CreateHotel puts the hotel on the shard with the fewest hotels (§9); its
// id then names that shard.
func (c Catalog) CreateHotel(ctx context.Context, in catalog.HotelInput) (domain.Hotel, error) {
	counts, err := each(ctx, c.r, func(ctx context.Context, sh *Shard) (int64, error) { return sh.Store.HotelCount(ctx) })
	if err != nil {
		return domain.Hotel{}, fmt.Errorf("create hotel: pick a shard: %w", err)
	}
	best := 0
	for k, n := range counts {
		if n < counts[best] {
			best = k
		}
	}
	return c.r.At(best).Catalog.CreateHotel(ctx, in)
}

// Hotel implements httpapi.Catalog.
func (c Catalog) Hotel(ctx context.Context, id int64) (domain.Hotel, error) {
	return c.r.ByHotel(id).Catalog.Hotel(ctx, id)
}

// Hotels lists every shard's hotels, by id.
func (c Catalog) Hotels(ctx context.Context) ([]domain.Hotel, error) {
	per, err := each(ctx, c.r, func(ctx context.Context, sh *Shard) ([]domain.Hotel, error) { return sh.Catalog.Hotels(ctx) })
	if err != nil {
		return nil, err
	}
	out := slices.Concat(per...)
	slices.SortFunc(out, func(a, b domain.Hotel) int { return cmp.Compare(a.ID, b.ID) })
	return out, nil
}

// UpdateHotel implements httpapi.Catalog.
func (c Catalog) UpdateHotel(ctx context.Context, id int64, in catalog.HotelInput) (domain.Hotel, error) {
	return c.r.ByHotel(id).Catalog.UpdateHotel(ctx, id, in)
}

// DeleteHotel implements httpapi.Catalog.
func (c Catalog) DeleteHotel(ctx context.Context, id int64) error {
	return c.r.ByHotel(id).Catalog.DeleteHotel(ctx, id)
}

// CreateRoomType creates it on its hotel's shard, whose sequence gives it an
// id with the same residue.
func (c Catalog) CreateRoomType(ctx context.Context, hotelID int64, in catalog.RoomTypeInput) (domain.RoomType, error) {
	return c.r.ByHotel(hotelID).Catalog.CreateRoomType(ctx, hotelID, in)
}

// RoomType implements httpapi.Catalog.
func (c Catalog) RoomType(ctx context.Context, id int64) (domain.RoomType, error) {
	return c.r.ByRoomType(id).Catalog.RoomType(ctx, id)
}

// RoomTypes implements httpapi.Catalog.
func (c Catalog) RoomTypes(ctx context.Context, hotelID int64) ([]domain.RoomType, error) {
	return c.r.ByHotel(hotelID).Catalog.RoomTypes(ctx, hotelID)
}

// UpdateRoomType implements httpapi.Catalog.
func (c Catalog) UpdateRoomType(ctx context.Context, id int64, in catalog.RoomTypeInput) (domain.RoomType, error) {
	return c.r.ByRoomType(id).Catalog.UpdateRoomType(ctx, id, in)
}

// DeleteRoomType implements httpapi.Catalog.
func (c Catalog) DeleteRoomType(ctx context.Context, id int64) error {
	return c.r.ByRoomType(id).Catalog.DeleteRoomType(ctx, id)
}

// CreateRoom implements httpapi.Catalog.
func (c Catalog) CreateRoom(ctx context.Context, hotelID int64, in catalog.RoomInput) (domain.Room, error) {
	return c.r.ByHotel(hotelID).Catalog.CreateRoom(ctx, hotelID, in)
}

// Room implements httpapi.Catalog.
func (c Catalog) Room(ctx context.Context, id int64) (domain.Room, error) {
	return c.r.ByRoom(id).Catalog.Room(ctx, id)
}

// Rooms implements httpapi.Catalog.
func (c Catalog) Rooms(ctx context.Context, hotelID int64) ([]domain.Room, error) {
	return c.r.ByHotel(hotelID).Catalog.Rooms(ctx, hotelID)
}

// UpdateRoom implements httpapi.Catalog.
func (c Catalog) UpdateRoom(ctx context.Context, id int64, in catalog.RoomInput) (domain.Room, error) {
	return c.r.ByRoom(id).Catalog.UpdateRoom(ctx, id, in)
}

// DeleteRoom implements httpapi.Catalog.
func (c Catalog) DeleteRoom(ctx context.Context, id int64) error {
	return c.r.ByRoom(id).Catalog.DeleteRoom(ctx, id)
}

// Rates routes by room type.
type Rates struct{ r *shard.Router[*Shard] }

// SetRates implements httpapi.Rates.
func (x Rates) SetRates(ctx context.Context, rt int64, first, last domain.Date, pricePaise int64) (int64, error) {
	return x.r.ByRoomType(rt).Rates.SetRates(ctx, rt, first, last, pricePaise)
}

// Rates implements httpapi.Rates.
func (x Rates) Rates(ctx context.Context, rt int64, first, last domain.Date) ([]domain.Rate, error) {
	return x.r.ByRoomType(rt).Rates.Rates(ctx, rt, first, last)
}

// Inventory routes slots by room type and availability by hotel.
type Inventory struct{ r *shard.Router[*Shard] }

// CreateSlots implements httpapi.Inventory.
func (i Inventory) CreateSlots(ctx context.Context, rt int64, first, last domain.Date, total int) (inventory.SlotsResult, error) {
	return i.r.ByRoomType(rt).Inventory.CreateSlots(ctx, rt, first, last, total)
}

// PatchSlot implements httpapi.Inventory.
func (i Inventory) PatchSlot(ctx context.Context, rt int64, night domain.Date, total int) (inventory.PatchResult, error) {
	return i.r.ByRoomType(rt).Inventory.PatchSlot(ctx, rt, night, total)
}

// Availability implements httpapi.Inventory.
func (i Inventory) Availability(ctx context.Context, hotelID int64, checkIn, checkOut domain.Date, rooms int) (inventory.Availability, error) {
	return i.r.ByHotel(hotelID).Inventory.Availability(ctx, hotelID, checkIn, checkOut, rooms)
}

// Booking routes a hold by its room type and a reservation by its UUID.
type Booking struct{ r *shard.Router[*Shard] }

// Hold implements httpapi.Booking.
func (b Booking) Hold(ctx context.Context, req booking.HoldRequest) (booking.HoldResult, error) {
	return b.r.ByRoomType(req.RoomTypeID).Booking.Hold(ctx, req)
}

// Get implements httpapi.Booking.
func (b Booking) Get(ctx context.Context, guestID string, id uuid.UUID) (domain.Reservation, error) {
	return b.r.ByUUID(id).Booking.Get(ctx, guestID, id)
}

// List asks every shard for the guest's reservations and merges them, newest
// first, cut to booking.ListLimit (§9).
func (b Booking) List(ctx context.Context, guestID string) ([]domain.Reservation, error) {
	per, err := each(ctx, b.r, func(ctx context.Context, sh *Shard) ([]domain.Reservation, error) {
		return sh.Booking.List(ctx, guestID)
	})
	if err != nil {
		return nil, err
	}
	if len(per) == 1 {
		return per[0], nil
	}
	return mergeNewestFirst(per, booking.ListLimit), nil
}

func mergeNewestFirst(per [][]domain.Reservation, limit int) []domain.Reservation {
	out := slices.Concat(per...)
	slices.SortStableFunc(out, func(a, b domain.Reservation) int {
		if c := b.CreatedAt.Compare(a.CreatedAt); c != 0 {
			return c
		}
		return cmp.Compare(b.ID.String(), a.ID.String())
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// CreatePaymentOrder implements httpapi.Booking.
func (b Booking) CreatePaymentOrder(ctx context.Context, guestID string, id uuid.UUID) (domain.Reservation, error) {
	return b.r.ByUUID(id).Booking.CreatePaymentOrder(ctx, guestID, id)
}

// Pay implements httpapi.Booking.
func (b Booking) Pay(ctx context.Context, guestID string, id uuid.UUID, paymentID string) (booking.PayResult, error) {
	return b.r.ByUUID(id).Booking.Pay(ctx, guestID, id, paymentID)
}

// Cancel implements httpapi.Booking.
func (b Booking) Cancel(ctx context.Context, guestID string, id uuid.UUID) (booking.CancelResult, error) {
	return b.r.ByUUID(id).Booking.Cancel(ctx, guestID, id)
}

// StaffCancel implements httpapi.Booking.
func (b Booking) StaffCancel(ctx context.Context, id uuid.UUID) (booking.CancelResult, error) {
	return b.r.ByUUID(id).Booking.StaffCancel(ctx, id)
}

// Waitlist routes a join by its room type and an entry by its UUID.
type Waitlist struct{ r *shard.Router[*Shard] }

// Join implements httpapi.Waitlist.
func (w Waitlist) Join(ctx context.Context, in waitlist.JoinRequest) (waitlist.JoinResult, error) {
	return w.r.ByRoomType(in.RoomTypeID).Waitlist.Join(ctx, in)
}

// Get implements httpapi.Waitlist.
func (w Waitlist) Get(ctx context.Context, guestID string, id uuid.UUID) (domain.WaitlistEntry, error) {
	return w.r.ByUUID(id).Waitlist.Get(ctx, guestID, id)
}

// Leave implements httpapi.Waitlist.
func (w Waitlist) Leave(ctx context.Context, guestID string, id uuid.UUID) (domain.WaitlistEntry, error) {
	return w.r.ByUUID(id).Waitlist.Leave(ctx, guestID, id)
}
