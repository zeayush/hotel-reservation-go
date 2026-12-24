package domain

import (
	"time"

	"github.com/google/uuid"
)

// WaitlistStatus is a waitlist entry's state:
//
//	WAITING → OFFERED (a hold exists for them) → FULFILLED (paid) | EXPIRED (offer lapsed)
//	WAITING | OFFERED → CANCELED (the guest left)
type WaitlistStatus string

// Waitlist statuses. The values match the Postgres enum.
const (
	WaitlistWaiting   WaitlistStatus = "WAITING"
	WaitlistOffered   WaitlistStatus = "OFFERED"
	WaitlistFulfilled WaitlistStatus = "FULFILLED"
	WaitlistExpired   WaitlistStatus = "EXPIRED"
	WaitlistCanceled  WaitlistStatus = "CANCELED"
)

// Active reports whether the entry is still in the queue or holding an offer.
func (s WaitlistStatus) Active() bool {
	switch s {
	case WaitlistWaiting, WaitlistOffered:
		return true
	case WaitlistFulfilled, WaitlistExpired, WaitlistCanceled:
		return false
	}
	return false
}

// WaitlistDemand is the span of the WAITING entries of one room type: what
// the promoter's safety-net pass walks.
type WaitlistDemand struct {
	RoomTypeID int64
	From, To   Date
}

// WaitlistEntry is a guest waiting for a sold-out stay.
type WaitlistEntry struct {
	ID                   uuid.UUID
	HotelID              int64
	RoomTypeID           int64
	CheckIn              Date
	CheckOut             Date
	Rooms                int
	GuestID              string
	Guest                Guest
	Status               WaitlistStatus
	OfferedReservationID uuid.UUID
	CreatedAt            time.Time
	UpdatedAt            time.Time
}
