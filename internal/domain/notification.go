package domain

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// NotificationStatus is a queued notification's state. The values match the
// Postgres enum.
type NotificationStatus string

// Notification statuses.
const (
	NotificationPending NotificationStatus = "PENDING"
	NotificationSent    NotificationStatus = "SENT"
	NotificationSkipped NotificationStatus = "SKIPPED" // the reservation moved on before it was due
	NotificationFailed  NotificationStatus = "FAILED"
)

// Notification kinds: the template keys in notification-system-go (§7).
const (
	KindBookingHeld         = "booking_held"
	KindHoldExpiring        = "hold_expiring"
	KindHoldExpired         = "hold_expired"
	KindBookingConfirmed    = "booking_confirmed"
	KindCheckinReminder     = "checkin_reminder"
	KindBookingCancelled    = "booking_cancelled"
	KindRefundProcessed     = "refund_processed"
	KindWaitlistJoined      = "waitlist_joined"
	KindWaitlistOffer       = "waitlist_offer"
	KindLatePaymentRefunded = "late_payment_refunded"
)

// Notification is a message queued in the same transaction as the change it
// reports, with its payload frozen then (N8), and sent by the reminders job
// at SendAt. Its ID is also notification-system-go's idempotency key.
type Notification struct {
	ID              uuid.UUID
	ReservationID   uuid.UUID // uuid.Nil for a waitlist-only notification
	WaitlistEntryID uuid.UUID // uuid.Nil unless it is about a waitlist entry
	Kind            string
	SendAt          time.Time
	Payload         json.RawMessage
	Status          NotificationStatus
	Attempts        int
	ExternalID      string
	LastError       string
	CreatedAt       time.Time
}
