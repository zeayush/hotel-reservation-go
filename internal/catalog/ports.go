package catalog

import (
	"context"
	"encoding/json"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

// Policies validates a room type's refund policy. *refund.Registry satisfies
// it.
type Policies interface {
	Validate(raw json.RawMessage) error
}

// Store is what the catalog needs from Postgres. *postgres.Store satisfies it.
type Store interface {
	CreateHotel(ctx context.Context, h domain.Hotel) (domain.Hotel, error)
	Hotel(ctx context.Context, id int64) (domain.Hotel, error)
	Hotels(ctx context.Context) ([]domain.Hotel, error)
	UpdateHotel(ctx context.Context, h domain.Hotel, today domain.Date) (domain.Hotel, error)
	DeleteHotel(ctx context.Context, id int64) error

	CreateRoomType(ctx context.Context, rt domain.RoomType) (domain.RoomType, error)
	RoomType(ctx context.Context, id int64) (domain.RoomType, domain.Hotel, error)
	RoomTypesForHotel(ctx context.Context, hotelID int64) ([]domain.RoomType, error)
	UpdateRoomType(ctx context.Context, rt domain.RoomType) (domain.RoomType, error)
	DeleteRoomType(ctx context.Context, id int64) error

	CreateRoom(ctx context.Context, r domain.Room) (domain.Room, error)
	Room(ctx context.Context, id int64) (domain.Room, error)
	RoomsForHotel(ctx context.Context, hotelID int64) ([]domain.Room, error)
	UpdateRoom(ctx context.Context, r domain.Room) (domain.Room, error)
	DeleteRoom(ctx context.Context, id int64) error
}
