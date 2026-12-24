package domain

import (
	"time"

	"github.com/google/uuid"
)

// ReservationStatus is a reservation's state. These are the book's statuses
// (System Design Interview Vol 2, ch. 7):
//
//	PENDING ──paid──► PAID ──cancel──► REFUNDED (or CANCELED when nothing is refunded)
//	   │  └──payment failed──► REJECTED
//	   └──cancel, or unpaid past its hold──► CANCELED
type ReservationStatus string

// Reservation statuses. The values match the Postgres enum.
const (
	StatusPending  ReservationStatus = "PENDING"
	StatusPaid     ReservationStatus = "PAID"
	StatusRejected ReservationStatus = "REJECTED"
	StatusCanceled ReservationStatus = "CANCELED"
	StatusRefunded ReservationStatus = "REFUNDED"
)

// HoldsInventory reports whether a reservation in s counts against inventory.
func (s ReservationStatus) HoldsInventory() bool {
	switch s {
	case StatusPending, StatusPaid:
		return true
	case StatusRejected, StatusCanceled, StatusRefunded:
		return false
	}
	return false
}

// Valid reports whether s is a known status.
func (s ReservationStatus) Valid() bool {
	switch s {
	case StatusPending, StatusPaid, StatusRejected, StatusCanceled, StatusRefunded:
		return true
	}
	return false
}

// Reservation sources.
const (
	SourceDirect   = "direct"
	SourceWaitlist = "waitlist"
)

// Cancel reasons. The values match the cancel_reason CHECK constraint.
const (
	CancelGuest          = "guest"
	CancelStaff          = "staff"
	CancelPaymentTimeout = "payment_timeout"
	CancelPaymentFailed  = "payment_failed"
)

// Guest is who the reservation is for. Email and phone are optional.
type Guest struct {
	Name  string
	Email string
	Phone string
}

// Reservation is Rooms rooms of one room type for the nights [CheckIn,
// CheckOut).
type Reservation struct {
	ID              uuid.UUID
	HotelID         int64
	RoomTypeID      int64
	CheckIn         Date
	CheckOut        Date
	Rooms           int
	GuestID         string
	Guest           Guest
	Status          ReservationStatus
	AmountPaise     int64
	Currency        string
	HoldExpiresAt   time.Time // zero unless the reservation was ever PENDING
	PaymentProvider string
	PaymentOrderID  string
	PaymentID       string
	PaidAt          time.Time
	CanceledAt      time.Time
	CancelReason    string
	RefundPaise     int64 // what the policy granted; 0 if none
	RefundID        string
	RefundedAt      time.Time
	IdempotencyKey  string
	RequestHash     []byte
	Source          string    // SourceDirect | SourceWaitlist
	WaitlistEntryID uuid.UUID // uuid.Nil unless Source is waitlist
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// Nights returns the reservation's nights: [CheckIn, CheckOut).
func (r Reservation) Nights() []Date { return Nights(r.CheckIn, r.CheckOut) }
