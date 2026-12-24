package waitlist

import (
	"context"

	"github.com/google/uuid"

	"github.com/zeayush/hotel-reservation-go/internal/booking"
	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

// Store is what the waitlist needs from Postgres. *postgres.Store provides
// every method except WithTx's signature, which cmd/api adapts.
type Store interface {
	WithTx(ctx context.Context, fn func(Tx) error) error
	RoomType(ctx context.Context, id int64) (domain.RoomType, domain.Hotel, error)
	SlotsForRoomType(ctx context.Context, rt int64, from, to domain.Date) ([]domain.Slot, error)
	WaitlistEntry(ctx context.Context, id uuid.UUID) (domain.WaitlistEntry, error)
	ActiveWaitlistEntry(ctx context.Context, guestID string, rt int64, checkIn, checkOut domain.Date) (domain.WaitlistEntry, error)
	WaitingEntries(ctx context.Context, rt int64, from, to domain.Date, limit int) ([]domain.WaitlistEntry, error)
	WaitlistDemand(ctx context.Context) ([]domain.WaitlistDemand, error)
	LeaveWaiting(ctx context.Context, id uuid.UUID) (domain.WaitlistEntry, bool, error)
	ExpireWaiting(ctx context.Context, id uuid.UUID) error
}

// Tx is what joining does in one transaction: the entry and its
// waitlist_joined message commit together.
type Tx interface {
	InsertWaitlistEntry(ctx context.Context, e domain.WaitlistEntry) (domain.WaitlistEntry, bool, error)
	QueueNotification(ctx context.Context, n domain.Notification) error
}

// Booking is the subset of *booking.Service the waitlist uses: an offer is a
// hold (§6.6), and leaving with an offer cancels it.
type Booking interface {
	Hold(ctx context.Context, req booking.HoldRequest) (booking.HoldResult, error)
	Cancel(ctx context.Context, guestID string, id uuid.UUID) (booking.CancelResult, error)
}
