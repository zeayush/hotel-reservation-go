package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/zeayush/hotel-reservation-go/internal/booking"
	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

// fakeBooking returns what its fields say. A nil func field fails the test if
// called.
type fakeBooking struct {
	t *testing.T

	hold        func(booking.HoldRequest) (booking.HoldResult, error)
	get         func(guestID string, id uuid.UUID) (domain.Reservation, error)
	list        func(guestID string) ([]domain.Reservation, error)
	order       func(guestID string, id uuid.UUID) (domain.Reservation, error)
	pay         func(guestID string, id uuid.UUID, paymentID string) (booking.PayResult, error)
	cancel      func(guestID string, id uuid.UUID) (booking.CancelResult, error)
	staffCancel func(id uuid.UUID) (booking.CancelResult, error)
}

func (f *fakeBooking) CreatePaymentOrder(_ context.Context, guestID string, id uuid.UUID) (domain.Reservation, error) {
	if f.order == nil {
		f.t.Fatal("unexpected CreatePaymentOrder")
	}
	return f.order(guestID, id)
}

func (f *fakeBooking) Pay(_ context.Context, guestID string, id uuid.UUID, paymentID string) (booking.PayResult, error) {
	if f.pay == nil {
		f.t.Fatal("unexpected Pay")
	}
	return f.pay(guestID, id, paymentID)
}

func (f *fakeBooking) Cancel(_ context.Context, guestID string, id uuid.UUID) (booking.CancelResult, error) {
	if f.cancel == nil {
		f.t.Fatal("unexpected Cancel")
	}
	return f.cancel(guestID, id)
}

func (f *fakeBooking) StaffCancel(_ context.Context, id uuid.UUID) (booking.CancelResult, error) {
	if f.staffCancel == nil {
		f.t.Fatal("unexpected StaffCancel")
	}
	return f.staffCancel(id)
}

func (f *fakeBooking) Hold(_ context.Context, req booking.HoldRequest) (booking.HoldResult, error) {
	if f.hold == nil {
		f.t.Fatal("unexpected Hold")
	}
	return f.hold(req)
}

func (f *fakeBooking) Get(_ context.Context, guestID string, id uuid.UUID) (domain.Reservation, error) {
	if f.get == nil {
		f.t.Fatal("unexpected Get")
	}
	return f.get(guestID, id)
}

func (f *fakeBooking) List(_ context.Context, guestID string) ([]domain.Reservation, error) {
	if f.list == nil {
		f.t.Fatal("unexpected List")
	}
	return f.list(guestID)
}

var resID = uuid.MustParse("0193f5a0-0000-7000-8000-000000000001")

func heldReservation(req booking.HoldRequest) domain.Reservation {
	return domain.Reservation{
		ID: resID, HotelID: 7, RoomTypeID: req.RoomTypeID, CheckIn: req.CheckIn, CheckOut: req.CheckOut,
		Rooms: req.Rooms, GuestID: req.GuestID, Guest: req.Guest,
		Status: domain.StatusPending, AmountPaise: 1_200_000, Currency: "INR",
		HoldExpiresAt: time.Date(2026, 12, 24, 10, 10, 0, 0, time.UTC), Source: domain.SourceDirect,
	}
}

const bookBody = `{"room_type_id":42,"check_in":"2026-12-24","check_out":"2026-12-26",
 "guest":{"name":"Test Guest","email":"guest@example.com","phone":"+919999999999"}}`

func bookCall(key string) call {
	return call{
		method: "POST", path: "/v1/reservations", body: bookBody,
		header: map[string]string{"X-User-ID": "u_123", "Idempotency-Key": key},
	}
}

func TestCreateReservation(t *testing.T) {
	h := newHarness(t)
	var got booking.HoldRequest
	h.booking.hold = func(req booking.HoldRequest) (booking.HoldResult, error) {
		got = req
		return booking.HoldResult{Reservation: heldReservation(req)}, nil
	}

	rec := h.do(t, bookCall("key-1"))
	wantStatus(t, rec, http.StatusCreated)
	if got.GuestID != "u_123" || got.IdempotencyKey != "key-1" || got.Rooms != 1 || got.Guest.Phone != "+919999999999" {
		t.Errorf("service got %+v; want guest u_123, key-1, rooms defaulted to 1", got)
	}
	if loc := rec.Header().Get("Location"); loc != "/v1/reservations/"+resID.String() {
		t.Errorf("Location = %q", loc)
	}
	if rec.Header().Get("Idempotent-Replayed") != "" {
		t.Error("a new hold must not say Idempotent-Replayed")
	}
	var body reservationResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.ID != resID || body.Status != "PENDING" || body.HoldExpiresAt.IsZero() || body.Payment != nil ||
		body.HotelID != 7 || !body.PaidAt.IsZero() || body.CancelReason != "" {
		t.Errorf("body = %s", rec.Body.String())
	}
}

func TestCreateReservation_Replay(t *testing.T) {
	h := newHarness(t)
	h.booking.hold = func(req booking.HoldRequest) (booking.HoldResult, error) {
		return booking.HoldResult{Reservation: heldReservation(req), Replayed: true}, nil
	}
	rec := h.do(t, bookCall("key-1"))
	wantStatus(t, rec, http.StatusOK)
	if rec.Header().Get("Idempotent-Replayed") != "true" {
		t.Error("replay without Idempotent-Replayed: true")
	}
}

func TestCreateReservation_Errors(t *testing.T) {
	tests := []struct {
		name   string
		c      call
		err    error // returned by the fake, if it is reached
		status int
		code   string
	}{
		{"no key", call{
			method: "POST", path: "/v1/reservations", body: bookBody,
			header: map[string]string{"X-User-ID": "u_123"},
		}, nil, 400, "IDEMPOTENCY_KEY_REQUIRED"},
		{"no user", call{
			method: "POST", path: "/v1/reservations", body: bookBody,
			header: map[string]string{"Idempotency-Key": "k"},
		}, nil, 401, "UNAUTHORIZED"},
		{"bad user", call{
			method: "POST", path: "/v1/reservations", body: bookBody,
			header: map[string]string{"Idempotency-Key": "k", "X-User-ID": "has space"},
		}, nil, 400, "VALIDATION_FAILED"},
		{"sold out", bookCall("k"), fmt.Errorf("hold: %w", domain.ErrSoldOut), 409, "SOLD_OUT"},
		{"busy", bookCall("k"), domain.ErrSlotBusy, 409, "SLOT_BUSY"},
		{"mismatch", bookCall("k"), domain.ErrIdempotencyMismatch, 422, "IDEMPOTENCY_MISMATCH"},
		{"not bookable", bookCall("k"), domain.ErrNotBookable, 404, "NOT_BOOKABLE"},
		{"invalid", bookCall("k"), domain.Invalid("check_in", "in the past"), 400, "VALIDATION_FAILED"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			h.booking.hold = func(booking.HoldRequest) (booking.HoldResult, error) {
				if tt.err == nil {
					t.Error("the service was reached")
				}
				return booking.HoldResult{}, tt.err
			}
			rec := h.do(t, tt.c)
			wantStatus(t, rec, tt.status)
			d := decodeErr(t, rec)
			if d.Code != tt.code {
				t.Errorf("code = %s, want %s", d.Code, tt.code)
			}
			if tt.code == "SOLD_OUT" && !d.WaitlistEligible {
				t.Error("SOLD_OUT without waitlist_eligible")
			}
		})
	}
}

func TestGetAndListReservations(t *testing.T) {
	h := newHarness(t)
	own := heldReservation(booking.HoldRequest{RoomTypeID: 42, Rooms: 1, GuestID: "u_123"})
	h.booking.get = func(guestID string, id uuid.UUID) (domain.Reservation, error) {
		if guestID != "u_123" || id != resID {
			return domain.Reservation{}, domain.ErrNotFound
		}
		return own, nil
	}
	h.booking.list = func(guestID string) ([]domain.Reservation, error) {
		if guestID != "u_123" {
			return nil, nil
		}
		return []domain.Reservation{own}, nil
	}
	user := map[string]string{"X-User-ID": "u_123"}

	rec := h.do(t, call{method: "GET", path: "/v1/reservations/" + resID.String(), header: user})
	wantStatus(t, rec, http.StatusOK)

	rec = h.do(t, call{method: "GET", path: "/v1/reservations/" + resID.String(), header: map[string]string{"X-User-ID": "u_other"}})
	wantStatus(t, rec, http.StatusNotFound)

	rec = h.do(t, call{method: "GET", path: "/v1/reservations/not-a-uuid", header: user})
	wantStatus(t, rec, http.StatusBadRequest)

	rec = h.do(t, call{method: "GET", path: "/v1/reservations", header: user})
	wantStatus(t, rec, http.StatusOK)
	var list reservationListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list.Reservations) != 1 {
		t.Errorf("list = %s (%v)", rec.Body.String(), err)
	}

	// An empty list is [], not null.
	rec = h.do(t, call{method: "GET", path: "/v1/reservations", header: map[string]string{"X-User-ID": "u_other"}})
	if got := rec.Body.String(); got != `{"reservations":[]}` {
		t.Errorf("empty list body = %s", got)
	}
}
