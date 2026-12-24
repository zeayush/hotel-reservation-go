package httpapi

import (
	"context"

	"github.com/google/uuid"

	"github.com/zeayush/hotel-reservation-go/internal/booking"
	"github.com/zeayush/hotel-reservation-go/internal/catalog"
	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/inventory"
	"github.com/zeayush/hotel-reservation-go/internal/waitlist"
)

// Catalog is the subset of *catalog.Service the handlers call.
type Catalog interface {
	CreateHotel(ctx context.Context, in catalog.HotelInput) (domain.Hotel, error)
	Hotel(ctx context.Context, id int64) (domain.Hotel, error)
	Hotels(ctx context.Context) ([]domain.Hotel, error)
	UpdateHotel(ctx context.Context, id int64, in catalog.HotelInput) (domain.Hotel, error)
	DeleteHotel(ctx context.Context, id int64) error

	CreateRoomType(ctx context.Context, hotelID int64, in catalog.RoomTypeInput) (domain.RoomType, error)
	RoomType(ctx context.Context, id int64) (domain.RoomType, error)
	RoomTypes(ctx context.Context, hotelID int64) ([]domain.RoomType, error)
	UpdateRoomType(ctx context.Context, id int64, in catalog.RoomTypeInput) (domain.RoomType, error)
	DeleteRoomType(ctx context.Context, id int64) error

	CreateRoom(ctx context.Context, hotelID int64, in catalog.RoomInput) (domain.Room, error)
	Room(ctx context.Context, id int64) (domain.Room, error)
	Rooms(ctx context.Context, hotelID int64) ([]domain.Room, error)
	UpdateRoom(ctx context.Context, id int64, in catalog.RoomInput) (domain.Room, error)
	DeleteRoom(ctx context.Context, id int64) error
}

// Rates is the subset of *rates.Service the handlers call.
type Rates interface {
	SetRates(ctx context.Context, rt int64, first, last domain.Date, pricePaise int64) (int64, error)
	Rates(ctx context.Context, rt int64, first, last domain.Date) ([]domain.Rate, error)
}

// Inventory is the subset of *inventory.Service the handlers call.
type Inventory interface {
	CreateSlots(ctx context.Context, rt int64, first, last domain.Date, total int) (inventory.SlotsResult, error)
	PatchSlot(ctx context.Context, rt int64, night domain.Date, total int) (inventory.PatchResult, error)
	Availability(ctx context.Context, hotelID int64, checkIn, checkOut domain.Date, rooms int) (inventory.Availability, error)
}

// Booking is the subset of *booking.Service the handlers call.
type Booking interface {
	Hold(ctx context.Context, req booking.HoldRequest) (booking.HoldResult, error)
	Get(ctx context.Context, guestID string, id uuid.UUID) (domain.Reservation, error)
	List(ctx context.Context, guestID string) ([]domain.Reservation, error)
	CreatePaymentOrder(ctx context.Context, guestID string, id uuid.UUID) (domain.Reservation, error)
	Pay(ctx context.Context, guestID string, id uuid.UUID, paymentID string) (booking.PayResult, error)
	Cancel(ctx context.Context, guestID string, id uuid.UUID) (booking.CancelResult, error)
	StaffCancel(ctx context.Context, id uuid.UUID) (booking.CancelResult, error)
}

// Waitlist is the subset of *waitlist.Service the handlers call.
type Waitlist interface {
	Join(ctx context.Context, in waitlist.JoinRequest) (waitlist.JoinResult, error)
	Get(ctx context.Context, guestID string, id uuid.UUID) (domain.WaitlistEntry, error)
	Leave(ctx context.Context, guestID string, id uuid.UUID) (domain.WaitlistEntry, error)
}

// FakeCheckoutFunc pays a fake-provider order and returns the payment's ID
// (§6.2). It is (*payment.Fake).Checkout.
type FakeCheckoutFunc func(ctx context.Context, orderID, outcome string) (string, error)

// PingFunc checks one dependency for /readyz.
type PingFunc func(ctx context.Context) error
