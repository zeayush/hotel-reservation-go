package domain

import (
	"time"

	"github.com/google/uuid"
)

// ReservationStatus is a reservation's state (PLAN.md §1):
//
//	PENDING_PAYMENT ──pay──► CONFIRMED ──cancel──► CANCELLED
//	       │  └──cancel──► CANCELLED
//	       └── hold expires ──► EXPIRED ──late payment──► CONFIRMED (if re-reserved)
type ReservationStatus string

// Reservation statuses. The values match the Postgres enum.
const (
	StatusPendingPayment ReservationStatus = "PENDING_PAYMENT"
	StatusConfirmed      ReservationStatus = "CONFIRMED"
	StatusCancelled      ReservationStatus = "CANCELLED"
	StatusExpired        ReservationStatus = "EXPIRED"
)

// HoldsInventory reports whether a reservation in s counts against inventory.
func (s ReservationStatus) HoldsInventory() bool {
	switch s {
	case StatusPendingPayment, StatusConfirmed:
		return true
	case StatusCancelled, StatusExpired:
		return false
	}
	return false
}

// Valid reports whether s is a known status.
func (s ReservationStatus) Valid() bool {
	switch s {
	case StatusPendingPayment, StatusConfirmed, StatusCancelled, StatusExpired:
		return true
	}
	return false
}

// Reservation sources.
const (
	SourceDirect   = "direct"
	SourceWaitlist = "waitlist"
)

// Guest is who the reservation is for. Email and phone are optional.
type Guest struct {
	Name  string
	Email string
	Phone string
}

// Reservation is a hold or a booking of Rooms rooms of one room type for the
// nights [CheckIn, CheckOut).
type Reservation struct {
	ID              uuid.UUID
	RoomTypeID      int64
	CheckIn         Date
	CheckOut        Date
	Rooms           int
	GuestID         string
	Guest           Guest
	Status          ReservationStatus
	AmountPaise     int64
	Currency        string
	HoldExpiresAt   time.Time // zero unless the reservation was ever a hold
	PaymentProvider string
	PaymentOrderID  string
	PaymentID       string
	IdempotencyKey  string
	RequestHash     []byte
	Source          string    // SourceDirect | SourceWaitlist
	WaitlistEntryID uuid.UUID // uuid.Nil unless Source is waitlist
	Version         int64
	ConfirmedAt     time.Time
	CancelledAt     time.Time
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// Nights returns the reservation's nights: [CheckIn, CheckOut).
func (r Reservation) Nights() []Date { return Nights(r.CheckIn, r.CheckOut) }
