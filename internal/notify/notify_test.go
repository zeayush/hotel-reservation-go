package notify

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

var res = domain.Reservation{
	ID:            uuid.MustParse("0193f5a0-0000-7000-8000-000000000001"),
	GuestID:       "u_1",
	Guest:         domain.Guest{Name: "Asha", Email: "asha@example.com", Phone: "+919999999999"},
	CheckIn:       domain.NewDate(2027, 1, 10),
	CheckOut:      domain.NewDate(2027, 1, 12),
	AmountPaise:   1_200_000,
	RefundPaise:   600_000,
	HoldExpiresAt: time.Date(2026, 12, 24, 10, 10, 0, 0, time.FixedZone("IST", 19800)),
}

// TestPayloads_CarryTheTemplateVariables checks each kind against the
// variables notification-system-go's hotel templates require
// (internal/template/seed/hotel), after the JSON round trip the row makes.
func TestPayloads_CarryTheTemplateVariables(t *testing.T) {
	t.Parallel()
	link := Link("http://localhost:8081", res)
	entry := domain.WaitlistEntry{GuestID: "u_2", CheckIn: res.CheckIn, CheckOut: res.CheckOut}
	tests := []struct {
		kind string
		p    Payload
		want []string
	}{
		{
			domain.KindBookingHeld, BookingHeld(res, "Demo Inn", link),
			[]string{"reservation_id", "check_in", "check_out", "amount_paise", "pay_link", "hold_expires_at", "hotel_name"},
		},
		{domain.KindHoldExpiring, HoldExpiring(res, link), []string{"reservation_id", "pay_link", "hold_expires_at"}},
		{domain.KindHoldExpired, HoldExpired(res), []string{"reservation_id", "check_in", "check_out"}},
		{
			domain.KindBookingConfirmed, BookingConfirmed(res, "Demo Inn", "Deluxe"),
			[]string{"reservation_id", "check_in", "amount_paise", "check_out", "hotel_name", "room_type"},
		},
		{
			domain.KindCheckinReminder, CheckinReminder(res, "Demo Inn", domain.TimeOfDay{Hour: 14}),
			[]string{"reservation_id", "check_in", "checkin_time", "hotel_name"},
		},
		{domain.KindBookingCancelled, BookingCancelled(res), []string{"reservation_id", "refund_amount_paise"}},
		{domain.KindRefundProcessed, RefundProcessed(res), []string{"reservation_id", "refund_amount_paise"}},
		{domain.KindLatePaymentRefunded, LatePaymentRefunded(res), []string{"reservation_id", "refund_amount_paise"}},
		{domain.KindWaitlistJoined, WaitlistJoined(entry, "Demo Inn"), []string{"check_in", "check_out", "hotel_name"}},
		{
			domain.KindWaitlistOffer, WaitlistOffer(res, "Demo Inn", link),
			[]string{"check_in", "check_out", "offer_link", "offer_expires_at", "hotel_name"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.kind, func(t *testing.T) {
			t.Parallel()
			raw, err := json.Marshal(tt.p)
			if err != nil {
				t.Fatal(err)
			}
			var back Payload
			if err := json.Unmarshal(raw, &back); err != nil {
				t.Fatal(err)
			}
			for _, k := range tt.want {
				if v, ok := back.Data[k]; !ok || v == "" {
					t.Errorf("%s: missing %q in %s", tt.kind, k, raw)
				}
			}
			if back.To.UserID == "" {
				t.Errorf("%s: no recipient", tt.kind)
			}
		})
	}
}

func TestPayloads_Formats(t *testing.T) {
	t.Parallel()
	d := BookingHeld(res, "", "x").Data
	if d["hold_expires_at"] != "2026-12-24T04:40:00Z" {
		t.Errorf("hold_expires_at = %v, want RFC3339 UTC", d["hold_expires_at"])
	}
	if d["check_in"] != "2027-01-10" {
		t.Errorf("check_in = %v", d["check_in"])
	}
	if _, ok := d["hotel_name"]; ok {
		t.Error("an empty hotel name must be left out")
	}
	if got := CheckinReminder(res, "", domain.TimeOfDay{Hour: 14, Minute: 30}).Data["checkin_time"]; got != "2:30 PM" {
		t.Errorf("checkin_time = %v", got)
	}
	noRefund := res
	noRefund.RefundPaise = 0
	if _, ok := BookingCancelled(noRefund).Data["refund_amount_paise"]; ok {
		t.Error("a cancel without a refund must not carry refund_amount_paise")
	}
	if l := Link("https://hotel.example", res); l != "https://hotel.example/v1/reservations/"+res.ID.String() {
		t.Errorf("link = %s", l)
	}
}

func TestRecording_FailsThenRecords(t *testing.T) {
	t.Parallel()
	r := NewRecording()
	m := Message{ID: res.ID, Kind: domain.KindBookingHeld}

	r.FailNext(1, true)
	if _, err := r.Send(t.Context(), m); !errors.Is(err, ErrPermanent) {
		t.Errorf("permanent failure = %v", err)
	}
	r.FailNext(1, false)
	if _, err := r.Send(t.Context(), m); err == nil || errors.Is(err, ErrPermanent) {
		t.Errorf("transient failure = %v", err)
	}
	if id, err := r.Send(t.Context(), m); err != nil || id != "rec:"+res.ID.String() {
		t.Errorf("send = %q, %v", id, err)
	}
	if len(r.Sent()) != 1 || len(r.Kind(domain.KindBookingHeld)) != 1 || len(r.Kind(domain.KindHoldExpired)) != 0 {
		t.Errorf("sent = %+v", r.Sent())
	}
}

func TestLog_MasksContactDetails(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	n := NewLog(slog.New(slog.NewJSONHandler(&buf, nil)))
	id, err := n.Send(t.Context(), Message{ID: res.ID, Kind: domain.KindBookingHeld, Payload: BookingHeld(res, "", "x")})
	if err != nil || id != "log:"+res.ID.String() {
		t.Fatalf("send = %q, %v", id, err)
	}
	out := buf.String()
	if strings.Contains(out, "asha@example.com") || strings.Contains(out, "9999999999") {
		t.Errorf("log leaks contact details: %s", out)
	}
	if !strings.Contains(out, "booking_held") {
		t.Errorf("log lacks the kind: %s", out)
	}
}
