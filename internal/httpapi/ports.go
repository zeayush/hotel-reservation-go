package httpapi

import (
	"context"

	"github.com/google/uuid"

	"github.com/zeayush/hotel-reservation-go/internal/booking"
	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/inventory"
)

// Booking is the subset of *booking.Service the handlers call.
type Booking interface {
	Hold(ctx context.Context, req booking.HoldRequest) (booking.HoldResult, error)
	Get(ctx context.Context, guestID string, id uuid.UUID) (domain.Reservation, error)
	List(ctx context.Context, guestID string) ([]domain.Reservation, error)
}

// PingFunc checks one dependency for /readyz.
type PingFunc func(ctx context.Context) error

// Inventory is the subset of *inventory.Service the handlers call.
type Inventory interface {
	CreateHotel(ctx context.Context, in inventory.NewHotel) (domain.Hotel, error)
	CreateRoomType(ctx context.Context, in inventory.NewRoomType) (domain.RoomType, error)
	CreateSlots(ctx context.Context, rt int64, first, last domain.Date, total int) (inventory.SlotsResult, error)
	PatchSlot(ctx context.Context, rt int64, night domain.Date, total int) (inventory.PatchResult, error)
	Availability(ctx context.Context, hotelID int64, checkIn, checkOut domain.Date, rooms int) (inventory.Availability, error)
}
