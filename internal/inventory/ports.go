package inventory

import (
	"context"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

// Store is what the inventory service needs from Postgres. *postgres.Store
// satisfies it.
type Store interface {
	CreateHotel(ctx context.Context, h domain.Hotel) (domain.Hotel, error)
	Hotel(ctx context.Context, id int64) (domain.Hotel, error)
	CreateRoomType(ctx context.Context, rt domain.RoomType) (domain.RoomType, error)
	RoomType(ctx context.Context, id int64) (domain.RoomType, domain.Hotel, error)
	RoomTypesForHotel(ctx context.Context, hotelID int64) ([]domain.RoomType, error)
	UpsertSlots(ctx context.Context, rt int64, first, last domain.Date, total int) ([]domain.Date, error)
	PatchSlot(ctx context.Context, rt int64, night domain.Date, total int) (int, error)
	SlotsForHotel(ctx context.Context, hotelID int64, checkIn, checkOut domain.Date) ([]domain.Slot, error)
}
