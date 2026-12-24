package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/waitlist"
)

// fakeWaitlist returns what its fields say. A nil func field fails the test
// if called.
type fakeWaitlist struct {
	t *testing.T

	join  func(waitlist.JoinRequest) (waitlist.JoinResult, error)
	get   func(guestID string, id uuid.UUID) (domain.WaitlistEntry, error)
	leave func(guestID string, id uuid.UUID) (domain.WaitlistEntry, error)
}

func (f *fakeWaitlist) Join(_ context.Context, in waitlist.JoinRequest) (waitlist.JoinResult, error) {
	if f.join == nil {
		f.t.Fatal("unexpected Join")
	}
	return f.join(in)
}

func (f *fakeWaitlist) Get(_ context.Context, guestID string, id uuid.UUID) (domain.WaitlistEntry, error) {
	if f.get == nil {
		f.t.Fatal("unexpected Get")
	}
	return f.get(guestID, id)
}

func (f *fakeWaitlist) Leave(_ context.Context, guestID string, id uuid.UUID) (domain.WaitlistEntry, error) {
	if f.leave == nil {
		f.t.Fatal("unexpected Leave")
	}
	return f.leave(guestID, id)
}

var entryID = uuid.MustParse("0193f5a0-0000-7000-8000-0000000000e1")

const joinBody = `{"room_type_id":3,"check_in":"2027-01-10","check_out":"2027-01-12",` +
	`"guest":{"name":"Asha","email":"asha@example.com"}}`

func waitingEntry(in waitlist.JoinRequest) domain.WaitlistEntry {
	return domain.WaitlistEntry{
		ID: entryID, HotelID: 7, RoomTypeID: in.RoomTypeID, CheckIn: in.CheckIn, CheckOut: in.CheckOut,
		Rooms: in.Rooms, GuestID: in.GuestID, Guest: in.Guest, Status: domain.WaitlistWaiting,
		CreatedAt: time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC),
	}
}

func TestJoinWaitlist(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprint("existing=", existing), func(t *testing.T) {
			h := newHarness(t)
			var got waitlist.JoinRequest
			h.waitlist.join = func(in waitlist.JoinRequest) (waitlist.JoinResult, error) {
				got = in
				return waitlist.JoinResult{Entry: waitingEntry(in), Existing: existing}, nil
			}
			rec := h.do(t, call{method: "POST", path: "/v1/waitlist", body: joinBody, header: guest})
			want := http.StatusCreated
			if existing {
				want = http.StatusOK
			}
			wantStatus(t, rec, want)
			if got.GuestID != "u_123" || got.Rooms != 1 || got.RoomTypeID != 3 || got.Guest.Email != "asha@example.com" {
				t.Errorf("service got %+v", got)
			}
			if loc := rec.Header().Get("Location"); loc != "/v1/waitlist/"+entryID.String() {
				t.Errorf("Location = %q", loc)
			}
			var body waitlistEntryResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if body.ID != entryID || body.Status != "WAITING" || body.OfferedReservationID != nil ||
				body.CheckIn != domain.NewDate(2027, 1, 10) {
				t.Errorf("body = %s", rec.Body.String())
			}
		})
	}
}

func TestJoinWaitlist_Errors(t *testing.T) {
	tests := []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"has room", fmt.Errorf("join: %w", domain.ErrAvailableBookDirectly), 409, "AVAILABLE_BOOK_DIRECTLY"},
		{"no slot", domain.ErrNotBookable, 404, "NOT_BOOKABLE"},
		{"no room type", domain.ErrNotFound, 404, "NOT_FOUND"},
		{"invalid", domain.Invalid("check_out", "must be after check_in"), 400, "VALIDATION_FAILED"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			h.waitlist.join = func(waitlist.JoinRequest) (waitlist.JoinResult, error) { return waitlist.JoinResult{}, tt.err }
			rec := h.do(t, call{method: "POST", path: "/v1/waitlist", body: joinBody, header: guest})
			wantStatus(t, rec, tt.status)
			if d := decodeErr(t, rec); d.Code != tt.code {
				t.Errorf("code = %s, want %s", d.Code, tt.code)
			}
		})
	}

	h := newHarness(t)
	wantStatus(t, h.do(t, call{method: "POST", path: "/v1/waitlist", body: joinBody}), http.StatusUnauthorized)
	wantStatus(t, h.do(t, call{method: "POST", path: "/v1/waitlist", body: `{"nope":1}`, header: guest}), http.StatusBadRequest)
}

func TestGetAndLeaveWaitlist(t *testing.T) {
	h := newHarness(t)
	resvID := uuid.MustParse("0193f5a0-0000-7000-8000-0000000000aa")
	h.waitlist.get = func(guestID string, id uuid.UUID) (domain.WaitlistEntry, error) {
		if guestID != "u_123" || id != entryID {
			return domain.WaitlistEntry{}, domain.ErrNotFound
		}
		return domain.WaitlistEntry{ID: id, Status: domain.WaitlistOffered, OfferedReservationID: resvID}, nil
	}
	h.waitlist.leave = func(guestID string, id uuid.UUID) (domain.WaitlistEntry, error) {
		return domain.WaitlistEntry{ID: id, Status: domain.WaitlistCanceled}, nil
	}

	rec := h.do(t, call{method: "GET", path: "/v1/waitlist/" + entryID.String(), header: guest})
	wantStatus(t, rec, http.StatusOK)
	var body waitlistEntryResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.OfferedReservationID == nil || *body.OfferedReservationID != resvID {
		t.Errorf("get body = %s (%v)", rec.Body.String(), err)
	}

	other := map[string]string{"X-User-ID": "u_456"}
	wantStatus(t, h.do(t, call{method: "GET", path: "/v1/waitlist/" + entryID.String(), header: other}), http.StatusNotFound)
	wantStatus(t, h.do(t, call{method: "GET", path: "/v1/waitlist/not-a-uuid", header: guest}), http.StatusBadRequest)

	rec = h.do(t, call{method: "DELETE", path: "/v1/waitlist/" + entryID.String(), header: guest})
	wantStatus(t, rec, http.StatusOK)
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Status != "CANCELED" {
		t.Errorf("leave body = %s (%v)", rec.Body.String(), err)
	}
}
