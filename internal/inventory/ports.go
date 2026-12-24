package inventory

import (
	"context"
	"time"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

// Store is what the inventory service needs from Postgres. *postgres.Store
// satisfies it.
type Store interface {
	Hotel(ctx context.Context, id int64) (domain.Hotel, error)
	RoomType(ctx context.Context, id int64) (domain.RoomType, domain.Hotel, error)
	RoomTypesForHotel(ctx context.Context, hotelID int64) ([]domain.RoomType, error)
	UpsertSlots(ctx context.Context, rt int64, first, last domain.Date, total int) ([]domain.Date, error)
	PatchSlot(ctx context.Context, rt int64, night domain.Date, total int) (int, error)
	SlotsForHotel(ctx context.Context, hotelID int64, checkIn, checkOut domain.Date) ([]domain.Slot, error)
	NightlyPricesForHotel(ctx context.Context, hotelID int64, from, to domain.Date) (map[int64][]domain.Rate, error)
	FillWindow(ctx context.Context, now time.Time, days int) (int64, error)
}

// SlotCache is the inventory cache (§8). *cache.Cache satisfies it.
type SlotCache interface {
	// Slots returns the nights [from, to) of each room type; complete is
	// false if any is missing.
	Slots(ctx context.Context, hotelID int64, roomTypes []int64, from, to domain.Date) ([]domain.Slot, bool, error)
	// Fill writes slots read from Postgres, through the version guard.
	Fill(ctx context.Context, slots []domain.Slot) error
}
