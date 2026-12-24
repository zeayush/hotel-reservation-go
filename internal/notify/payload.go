package notify

import (
	"fmt"
	"time"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

// Recipient is who a message goes to: the guest as they gave themselves at
// booking time.
type Recipient struct {
	UserID string `json:"user_id"`
	Name   string `json:"name,omitempty"`
	Email  string `json:"email,omitempty"`
	Phone  string `json:"phone,omitempty"`
}

// Payload is what the notifications row stores, frozen when it is queued
// (N8): a later change to the reservation doesn't rewrite a queued message.
// Data's keys are the template variables in notification-system-go's
// internal/template/seed/hotel.
type Payload struct {
	To   Recipient      `json:"to"`
	Data map[string]any `json:"data"`
}

func to(guestID string, g domain.Guest) Recipient {
	return Recipient{UserID: guestID, Name: g.Name, Email: g.Email, Phone: g.Phone}
}

// Link is the guest's link to a reservation: where they pay a hold or an
// offer. base is PUBLIC_URL.
func Link(base string, r domain.Reservation) string {
	return fmt.Sprintf("%s/v1/reservations/%s", base, r.ID)
}

func stay(r domain.Reservation) map[string]any {
	return map[string]any{
		"reservation_id": r.ID.String(),
		"check_in":       r.CheckIn.String(),
		"check_out":      r.CheckOut.String(),
	}
}

func withHotel(d map[string]any, hotelName string) map[string]any {
	if hotelName != "" {
		d["hotel_name"] = hotelName
	}
	return d
}

func instant(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// BookingHeld is booking_held: the hold is placed; pay by hold_expires_at.
func BookingHeld(r domain.Reservation, hotelName, link string) Payload {
	d := withHotel(stay(r), hotelName)
	d["amount_paise"] = r.AmountPaise
	d["pay_link"] = link
	d["hold_expires_at"] = instant(r.HoldExpiresAt)
	return Payload{To: to(r.GuestID, r.Guest), Data: d}
}

// HoldExpiring is hold_expiring: the payment reminder before the hold ends.
func HoldExpiring(r domain.Reservation, link string) Payload {
	return Payload{To: to(r.GuestID, r.Guest), Data: map[string]any{
		"reservation_id":  r.ID.String(),
		"pay_link":        link,
		"hold_expires_at": instant(r.HoldExpiresAt),
	}}
}

// HoldExpired is hold_expired: the unpaid hold was canceled.
func HoldExpired(r domain.Reservation) Payload {
	return Payload{To: to(r.GuestID, r.Guest), Data: stay(r)}
}

// BookingConfirmed is booking_confirmed: the payment was accepted.
func BookingConfirmed(r domain.Reservation, hotelName, roomType string) Payload {
	d := withHotel(stay(r), hotelName)
	d["amount_paise"] = r.AmountPaise
	if roomType != "" {
		d["room_type"] = roomType
	}
	return Payload{To: to(r.GuestID, r.Guest), Data: d}
}

// CheckinReminder is checkin_reminder, sent a lead before check-in.
func CheckinReminder(r domain.Reservation, hotelName string, checkin domain.TimeOfDay) Payload {
	d := withHotel(map[string]any{
		"reservation_id": r.ID.String(),
		"check_in":       r.CheckIn.String(),
	}, hotelName)
	d["checkin_time"] = time.Date(2000, 1, 1, checkin.Hour, checkin.Minute, 0, 0, time.UTC).Format("3:04 PM")
	return Payload{To: to(r.GuestID, r.Guest), Data: d}
}

// BookingCancelled is booking_cancelled, with the refund if there is one.
func BookingCancelled(r domain.Reservation) Payload {
	d := map[string]any{"reservation_id": r.ID.String()}
	if r.RefundPaise > 0 {
		d["refund_amount_paise"] = r.RefundPaise
	}
	return Payload{To: to(r.GuestID, r.Guest), Data: d}
}

// RefundProcessed is refund_processed: the provider accepted the refund.
func RefundProcessed(r domain.Reservation) Payload {
	return Payload{To: to(r.GuestID, r.Guest), Data: map[string]any{
		"reservation_id":      r.ID.String(),
		"refund_amount_paise": r.RefundPaise,
	}}
}

// LatePaymentRefunded is late_payment_refunded (N4).
func LatePaymentRefunded(r domain.Reservation) Payload {
	return Payload{To: to(r.GuestID, r.Guest), Data: map[string]any{
		"reservation_id":      r.ID.String(),
		"refund_amount_paise": r.RefundPaise,
	}}
}

// WaitlistJoined is waitlist_joined.
func WaitlistJoined(e domain.WaitlistEntry, hotelName string) Payload {
	return Payload{To: to(e.GuestID, e.Guest), Data: withHotel(map[string]any{
		"check_in":  e.CheckIn.String(),
		"check_out": e.CheckOut.String(),
	}, hotelName)}
}

// WaitlistOffer is waitlist_offer: r is the hold made for the entry; it is
// the guest's until r's hold ends.
func WaitlistOffer(r domain.Reservation, hotelName, link string) Payload {
	d := withHotel(stay(r), hotelName)
	d["offer_link"] = link
	d["offer_expires_at"] = instant(r.HoldExpiresAt)
	return Payload{To: to(r.GuestID, r.Guest), Data: d}
}
