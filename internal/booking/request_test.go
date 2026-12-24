package booking

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

var today = domain.NewDate(2026, 12, 24)

func validRequest() HoldRequest {
	return HoldRequest{
		RoomTypeID:     42,
		CheckIn:        today,
		CheckOut:       today.AddDays(2),
		Rooms:          1,
		GuestID:        "u_123",
		Guest:          domain.Guest{Name: "Test Guest", Email: "guest@example.com", Phone: "+919999999999"},
		IdempotencyKey: "01J9Z8-key",
	}.normalized()
}

func TestValidate(t *testing.T) {
	t.Parallel()
	entry := uuid.Must(uuid.NewV7())
	tests := []struct {
		name  string
		edit  func(*HoldRequest)
		field string // "" = valid
	}{
		{"valid", func(*HoldRequest) {}, ""},
		{"check-in today", func(r *HoldRequest) { r.CheckIn, r.CheckOut = today, today.AddDays(1) }, ""},
		{"check-in yesterday", func(r *HoldRequest) { r.CheckIn = today.AddDays(-1) }, "check_in"},
		{"zero nights", func(r *HoldRequest) { r.CheckOut = r.CheckIn }, "check_out"},
		{"30 nights", func(r *HoldRequest) { r.CheckOut = r.CheckIn.AddDays(30) }, ""},
		{"31 nights", func(r *HoldRequest) { r.CheckOut = r.CheckIn.AddDays(31) }, "check_out"},
		{"0 rooms", func(r *HoldRequest) { r.Rooms = 0 }, "rooms"},
		{"11 rooms", func(r *HoldRequest) { r.Rooms = 11 }, "rooms"},
		{"no room type", func(r *HoldRequest) { r.RoomTypeID = 0 }, "room_type_id"},
		{"no guest id", func(r *HoldRequest) { r.GuestID = "" }, "X-User-ID"},
		{"no guest name", func(r *HoldRequest) { r.Guest.Name = "" }, "guest.name"},
		{"no email or phone", func(r *HoldRequest) { r.Guest.Email, r.Guest.Phone = "", "" }, ""},
		{"display-name email", func(r *HoldRequest) { r.Guest.Email = "Asha <asha@example.com>" }, "guest.email"},
		{"bad email", func(r *HoldRequest) { r.Guest.Email = "asha" }, "guest.email"},
		{"local phone", func(r *HoldRequest) { r.Guest.Phone = "09999999999" }, "guest.phone"},
		{"no key", func(r *HoldRequest) { r.IdempotencyKey = "" }, "Idempotency-Key"},
		{"key 128", func(r *HoldRequest) { r.IdempotencyKey = strings.Repeat("k", 128) }, ""},
		{"key 129", func(r *HoldRequest) { r.IdempotencyKey = strings.Repeat("k", 129) }, "Idempotency-Key"},
		{"key with newline", func(r *HoldRequest) { r.IdempotencyKey = "a\nb" }, "Idempotency-Key"},
		{"guest in promoter namespace", func(r *HoldRequest) { r.IdempotencyKey = "waitlist:x" }, "Idempotency-Key"},
		{"waitlist hold", func(r *HoldRequest) {
			r.Source, r.WaitlistEntryID, r.IdempotencyKey = domain.SourceWaitlist, entry, WaitlistKey(entry)
		}, ""},
		{"waitlist hold with a client key", func(r *HoldRequest) {
			r.Source, r.WaitlistEntryID = domain.SourceWaitlist, entry
		}, "source"},
		{"direct hold with an entry", func(r *HoldRequest) { r.WaitlistEntryID = entry }, "source"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := validRequest()
			tt.edit(&r)
			err := r.Validate(today)
			if tt.field == "" {
				if err != nil {
					t.Errorf("Validate = %v, want nil", err)
				}
				return
			}
			var ve *domain.ValidationError
			if !errors.As(err, &ve) || ve.Field != tt.field {
				t.Errorf("Validate = %v, want a validation error on %q", err, tt.field)
			}
		})
	}
}

// "Today" is the hotel's: at 20:00 UTC on the 23rd it is already the 24th in
// Kolkata, so a check-in on the 23rd is in the past there.
func TestValidate_TodayInHotelTimezone(t *testing.T) {
	t.Parallel()
	kolkata, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 23, 20, 0, 0, 0, time.UTC)
	hotelToday := domain.DateOf(now, kolkata)
	if hotelToday != today {
		t.Fatalf("hotel today = %s, want %s", hotelToday, today)
	}
	r := validRequest()
	r.CheckIn, r.CheckOut = domain.NewDate(2026, 12, 23), today
	if err := r.Validate(hotelToday); err == nil {
		t.Error("check-in on the hotel's yesterday accepted")
	}
}

func TestHash(t *testing.T) {
	t.Parallel()
	base := validRequest()

	// The same body with fields in another order is the same request: the hash
	// is over a struct, never the client's bytes.
	var a, b struct {
		RoomTypeID int64       `json:"room_type_id"`
		CheckIn    domain.Date `json:"check_in"`
		CheckOut   domain.Date `json:"check_out"`
		Rooms      int         `json:"rooms"`
	}
	_ = json.Unmarshal([]byte(`{"room_type_id":42,"check_in":"2026-12-24","check_out":"2026-12-26","rooms":1}`), &a)
	_ = json.Unmarshal([]byte(`{"rooms":1,"check_out":"2026-12-26","check_in":"2026-12-24","room_type_id":42}`), &b)
	ra, rb := base, base
	ra.RoomTypeID, ra.CheckIn, ra.CheckOut, ra.Rooms = a.RoomTypeID, a.CheckIn, a.CheckOut, a.Rooms
	rb.RoomTypeID, rb.CheckIn, rb.CheckOut, rb.Rooms = b.RoomTypeID, b.CheckIn, b.CheckOut, b.Rooms
	if !bytes.Equal(ra.Hash(), rb.Hash()) {
		t.Error("reordered JSON fields hash differently")
	}

	// Server-side values don't change the hash: a config change must not turn
	// a replay into a mismatch.
	ttl := base
	ttl.HoldTTL = time.Hour
	if !bytes.Equal(base.Hash(), ttl.Hash()) {
		t.Error("HoldTTL changed the hash")
	}

	// Whitespace is normalised before hashing.
	spaced := base
	spaced.Guest.Name = "  Test Guest "
	if !bytes.Equal(base.Hash(), spaced.normalized().Hash()) {
		t.Error("surrounding whitespace changed the hash")
	}

	for name, edit := range map[string]func(*HoldRequest){
		"rooms":     func(r *HoldRequest) { r.Rooms = 2 },
		"check_out": func(r *HoldRequest) { r.CheckOut = r.CheckOut.AddDays(1) },
		"email":     func(r *HoldRequest) { r.Guest.Email = "other@example.com" },
	} {
		r := base
		edit(&r)
		if bytes.Equal(base.Hash(), r.Hash()) {
			t.Errorf("changing %s didn't change the hash", name)
		}
	}
}
