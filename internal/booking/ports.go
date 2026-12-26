package booking

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/refund"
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
	// RoomTypeIncludingDeleted is for reservations made before a soft delete:
	// cancelling one still needs its policy and check-in time.
	RoomTypeIncludingDeleted(ctx context.Context, id int64) (domain.RoomType, domain.Hotel, error)
	// NightlyPrices returns the price of each night of [from, to): its rate, or
	// the room type's base price (F7).
	NightlyPrices(ctx context.Context, rt int64, from, to domain.Date) ([]domain.Rate, error)
	ReservationByKey(ctx context.Context, guestID, key string) (domain.Reservation, error)
	Reservation(ctx context.Context, id uuid.UUID) (domain.Reservation, error)
	ReservationsForGuest(ctx context.Context, guestID string, limit int) ([]domain.Reservation, error)

	// SetPaymentOrder stores the provider order on a PENDING reservation with
	// none, and returns the row as it now is.
	SetPaymentOrder(ctx context.Context, id uuid.UUID, provider, orderID string) (domain.Reservation, error)
	// ClaimDueRefunds returns reservations whose refund is owed and due at
	// now, after scheduling each one's next try (N5).
	ClaimDueRefunds(ctx context.Context, now time.Time, limit int) ([]domain.Reservation, error)
	// ArchiveReservations moves finished reservations that checked out before
	// before to the archive, at most limit of them, and returns how many (F23).
	ArchiveReservations(ctx context.Context, before domain.Date, limit int) (int, error)
}

// Tx is what booking does inside a transaction, in the global lock order:
// reservation row → inventory rows → waitlist entry row (§5.3). Every state
// change returns ok = false when the reservation was no longer in the expected
// state.
type Tx interface {
	// InsertReservation is the first write of a hold (N2). inserted is false
	// when the guest already has a reservation with this key.
	InsertReservation(ctx context.Context, r domain.Reservation, holdTTL time.Duration) (stored domain.Reservation, inserted bool, err error)
	ReadSlots(ctx context.Context, rt int64, from, to domain.Date) ([]domain.Slot, error)
	ReserveSlots(ctx context.Context, rt int64, nights []domain.Date, versions []int64, rooms int) (int64, error)
	// ReleaseSlots returns the nights it changed; the caller checks it.
	ReleaseSlots(ctx context.Context, rt int64, from, to domain.Date, rooms int) (int64, error)

	MarkPaid(ctx context.Context, id uuid.UUID, paymentID string) (domain.Reservation, bool, error)
	Reject(ctx context.Context, id uuid.UUID) (domain.Reservation, bool, error)
	Cancel(ctx context.Context, id uuid.UUID, from domain.ReservationStatus, reason string, refundPaise *int64) (domain.Reservation, bool, error)
	RecordLatePayment(ctx context.Context, id uuid.UUID, paymentID string) (domain.Reservation, bool, error)
	MarkRefunded(ctx context.Context, id uuid.UUID, refundID string) (domain.Reservation, bool, error)
	ClaimExpired(ctx context.Context, before time.Time) (domain.Reservation, bool, error)

	// QueueNotification queues a message in this transaction (F20, N8); a
	// duplicate of (reservation, entry, kind) is ignored.
	QueueNotification(ctx context.Context, n domain.Notification) error
	// MarkOffered is WAITING → OFFERED for an offer's hold (N6). ok is false
	// if the entry is no longer WAITING.
	MarkOffered(ctx context.Context, entryID, reservationID uuid.UUID) (bool, error)
	// EndOffer moves an OFFERED entry on with its hold; any other entry is
	// left alone.
	EndOffer(ctx context.Context, entryID uuid.UUID, to domain.WaitlistStatus) error
}

// Policies turns a room type's stored refund policy into a refund.Policy.
// *refund.Registry satisfies it.
type Policies interface {
	Parse(raw json.RawMessage) (refund.Policy, error)
}
