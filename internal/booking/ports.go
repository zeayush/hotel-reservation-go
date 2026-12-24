package booking

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

// Store is what booking needs outside a transaction. *postgres.Store provides
// every method except WithTx's signature: cmd/* adapts it (see
// cmd/api's bookingStore), because Go can't convert func(*postgres.Tx) to
// func(booking.Tx).
type Store interface {
	// WithTx runs fn in one READ COMMITTED transaction: commit on nil, roll
	// back on error, and return fn's error unchanged.
	WithTx(ctx context.Context, fn func(Tx) error) error
	RoomType(ctx context.Context, id int64) (domain.RoomType, domain.Hotel, error)
	ReservationByKey(ctx context.Context, guestID, key string) (domain.Reservation, error)
	Reservation(ctx context.Context, id uuid.UUID) (domain.Reservation, error)
	ReservationsForGuest(ctx context.Context, guestID string, limit int) ([]domain.Reservation, error)
}

// Tx is what booking does inside a transaction, in the global lock order:
// reservation row → inventory rows → waitlist entry row (Conventions §6).
//
// TODO(store/postgres/outbox.go, Day 5): InsertOutbox.
// TODO(store/postgres/notifications.go, Day 6): EnqueueNotification (A10).
// TODO(store/postgres/waitlist.go, Day 6): MarkOffered (A9).
type Tx interface {
	// InsertReservation is the first write of a hold (A1). inserted is false
	// when the guest already has a reservation with this key.
	InsertReservation(ctx context.Context, r domain.Reservation, holdTTL time.Duration) (stored domain.Reservation, inserted bool, err error)
	ReadSlots(ctx context.Context, rt int64, from, to domain.Date) ([]domain.Slot, error)
	ReserveSlots(ctx context.Context, rt int64, nights []domain.Date, versions []int64, rooms int) (int64, error)
	// NaiveReserve overwrites total_reserved, unconditionally: the naive
	// strategy's lost update. Demo only.
	NaiveReserve(ctx context.Context, rt int64, nights []domain.Date, reserved []int64) error
}
