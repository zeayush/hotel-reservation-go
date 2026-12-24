package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/platform/clock"
	"github.com/zeayush/hotel-reservation-go/internal/refund"
)

// fakeStore is just enough of Store for the service's own logic. The SQL is
// tested against real Postgres in store/postgres.
type fakeStore struct {
	hotels    map[int64]domain.Hotel
	roomTypes []domain.RoomType
	rooms     []domain.Room
	today     domain.Date // what UpdateHotel was given
}

func (f *fakeStore) CreateHotel(_ context.Context, h domain.Hotel) (domain.Hotel, error) {
	if f.hotels == nil {
		f.hotels = map[int64]domain.Hotel{}
	}
	h.ID = int64(len(f.hotels) + 1)
	f.hotels[h.ID] = h
	return h, nil
}

func (f *fakeStore) Hotel(_ context.Context, id int64) (domain.Hotel, error) {
	h, ok := f.hotels[id]
	if !ok {
		return domain.Hotel{}, domain.ErrNotFound
	}
	return h, nil
}

func (f *fakeStore) Hotels(context.Context) ([]domain.Hotel, error) { return nil, nil }

func (f *fakeStore) UpdateHotel(_ context.Context, h domain.Hotel, today domain.Date) (domain.Hotel, error) {
	if _, ok := f.hotels[h.ID]; !ok {
		return domain.Hotel{}, domain.ErrNotFound
	}
	f.hotels[h.ID], f.today = h, today
	return h, nil
}

func (f *fakeStore) DeleteHotel(_ context.Context, id int64) error {
	if _, ok := f.hotels[id]; !ok {
		return domain.ErrNotFound
	}
	delete(f.hotels, id)
	return nil
}

func (f *fakeStore) CreateRoomType(_ context.Context, rt domain.RoomType) (domain.RoomType, error) {
	if _, ok := f.hotels[rt.HotelID]; !ok {
		return domain.RoomType{}, domain.ErrNotFound
	}
	rt.ID = int64(len(f.roomTypes) + 1)
	f.roomTypes = append(f.roomTypes, rt)
	return rt, nil
}

func (f *fakeStore) RoomType(_ context.Context, id int64) (domain.RoomType, domain.Hotel, error) {
	for _, rt := range f.roomTypes {
		if rt.ID == id {
			return rt, f.hotels[rt.HotelID], nil
		}
	}
	return domain.RoomType{}, domain.Hotel{}, domain.ErrNotFound
}

func (f *fakeStore) RoomTypesForHotel(_ context.Context, hotelID int64) ([]domain.RoomType, error) {
	var out []domain.RoomType
	for _, rt := range f.roomTypes {
		if rt.HotelID == hotelID {
			out = append(out, rt)
		}
	}
	return out, nil
}

func (f *fakeStore) UpdateRoomType(_ context.Context, rt domain.RoomType) (domain.RoomType, error) {
	return rt, nil
}

func (f *fakeStore) DeleteRoomType(context.Context, int64) error { return nil }

func (f *fakeStore) CreateRoom(_ context.Context, r domain.Room) (domain.Room, error) {
	r.ID = int64(len(f.rooms) + 1)
	f.rooms = append(f.rooms, r)
	return r, nil
}

func (f *fakeStore) Room(context.Context, int64) (domain.Room, error) {
	return domain.Room{}, domain.ErrNotFound
}

func (f *fakeStore) RoomsForHotel(context.Context, int64) ([]domain.Room, error) { return f.rooms, nil }

func (f *fakeStore) UpdateRoom(_ context.Context, r domain.Room) (domain.Room, error) { return r, nil }

func (f *fakeStore) DeleteRoom(context.Context, int64) error { return nil }

func isValidation(err error, field string) bool {
	var ve *domain.ValidationError
	return errors.As(err, &ve) && ve.Field == field
}

func newService(f *fakeStore) *Service {
	return New(f, clock.NewManual(time.Date(2027, 3, 9, 20, 0, 0, 0, time.UTC)), refund.DefaultRegistry())
}

func intp(n int) *int { return &n }

func TestCreateHotel_DefaultsAndValidation(t *testing.T) {
	t.Parallel()
	s := newService(&fakeStore{})
	ctx := t.Context()

	h, err := s.CreateHotel(ctx, HotelInput{Name: "  Demo Inn "})
	if err != nil {
		t.Fatal(err)
	}
	if h.ID == 0 || h.Name != "Demo Inn" || h.Timezone != DefaultTimezone ||
		h.CheckinTime != (domain.TimeOfDay{Hour: 14}) || h.OverbookingPct != 10 {
		t.Errorf("defaults: %+v", h)
	}
	if h, err := s.CreateHotel(ctx, HotelInput{Name: "X", OverbookingPct: intp(0)}); err != nil || h.OverbookingPct != 0 {
		t.Errorf("explicit 0%% overbooking = %+v, %v", h, err)
	}

	for _, tt := range []struct {
		in    HotelInput
		field string
	}{
		{HotelInput{Name: ""}, "name"},
		{HotelInput{Name: "X", Timezone: "Mars/Olympus"}, "timezone"},
		{HotelInput{Name: "X", Timezone: "Local"}, "timezone"},
		{HotelInput{Name: "X", OverbookingPct: intp(-1)}, "overbooking_pct"},
		{HotelInput{Name: "X", OverbookingPct: intp(101)}, "overbooking_pct"},
	} {
		if _, err := s.CreateHotel(ctx, tt.in); !isValidation(err, tt.field) {
			t.Errorf("%+v: got %v, want a validation error on %s", tt.in, err, tt.field)
		}
	}
}

// The store is told the hotel's today in its new timezone: 20:00 UTC on the
// 9th is already the 10th in Kolkata, still the 9th in New York.
func TestUpdateHotel_TodayInTheHotelsTimezone(t *testing.T) {
	t.Parallel()
	f := &fakeStore{}
	s := newService(f)
	ctx := t.Context()
	h, err := s.CreateHotel(ctx, HotelInput{Name: "Demo Inn"})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := s.UpdateHotel(ctx, h.ID, HotelInput{Name: "Demo Inn", OverbookingPct: intp(5)}); err != nil {
		t.Fatal(err)
	}
	if want := domain.NewDate(2027, 3, 10); f.today != want {
		t.Errorf("Kolkata today = %s, want %s", f.today, want)
	}
	if _, err := s.UpdateHotel(ctx, h.ID, HotelInput{Name: "Demo Inn", Timezone: "America/New_York"}); err != nil {
		t.Fatal(err)
	}
	if want := domain.NewDate(2027, 3, 9); f.today != want {
		t.Errorf("New York today = %s, want %s", f.today, want)
	}

	if _, err := s.UpdateHotel(ctx, 99, HotelInput{Name: "X"}); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("missing hotel: %v", err)
	}
	if _, err := s.UpdateHotel(ctx, h.ID, HotelInput{Name: ""}); !isValidation(err, "name") {
		t.Errorf("empty name: %v", err)
	}
}

func TestCreateRoomType_Validation(t *testing.T) {
	t.Parallel()
	s := newService(&fakeStore{hotels: map[int64]domain.Hotel{1: {ID: 1}}})
	ctx := t.Context()

	rt, err := s.CreateRoomType(ctx, 1, RoomTypeInput{Name: "Deluxe", PricePaise: 600_000})
	if err != nil {
		t.Fatal(err)
	}
	if string(rt.RefundPolicy) != DefaultRefundPolicy || rt.HotelID != 1 {
		t.Errorf("created = %+v", rt)
	}
	if _, err := s.CreateRoomType(ctx, 2, RoomTypeInput{Name: "X"}); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("missing hotel: %v", err)
	}

	for _, tt := range []struct {
		in    RoomTypeInput
		field string
	}{
		{RoomTypeInput{Name: ""}, "name"},
		{RoomTypeInput{Name: "X", PricePaise: -1}, "price_paise"},
		{RoomTypeInput{Name: "X", RefundPolicy: json.RawMessage(`"full"`)}, "refund_policy"},
		{RoomTypeInput{Name: "X", RefundPolicy: json.RawMessage(`{"params":{}}`)}, "refund_policy.name"},
		{RoomTypeInput{Name: "X", RefundPolicy: json.RawMessage(`{"name":"half"}`)}, "refund_policy.name"},
		{RoomTypeInput{Name: "X", RefundPolicy: json.RawMessage(`{"name":"tiered"}`)}, "refund_policy.params"},
	} {
		if _, err := s.CreateRoomType(ctx, 1, tt.in); !isValidation(err, tt.field) {
			t.Errorf("%+v: got %v, want a validation error on %s", tt.in, err, tt.field)
		}
		if _, err := s.UpdateRoomType(ctx, 1, tt.in); !isValidation(err, tt.field) {
			t.Errorf("update %+v: got %v, want a validation error on %s", tt.in, err, tt.field)
		}
	}
}

func TestListsOfAMissingHotelAreNotFound(t *testing.T) {
	t.Parallel()
	s := newService(&fakeStore{})
	if _, err := s.RoomTypes(t.Context(), 1); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("RoomTypes: %v", err)
	}
	if _, err := s.Rooms(t.Context(), 1); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("Rooms: %v", err)
	}
}

func TestCreateRoom_DefaultsAndValidation(t *testing.T) {
	t.Parallel()
	s := newService(&fakeStore{})
	ctx := t.Context()

	r, err := s.CreateRoom(ctx, 1, RoomInput{RoomTypeID: 2, Number: " 101 "})
	if err != nil {
		t.Fatal(err)
	}
	if r.HotelID != 1 || r.Number != "101" || !r.Available || r.Floor != nil {
		t.Errorf("defaults: %+v", r)
	}
	no := false
	if r, err := s.CreateRoom(ctx, 1, RoomInput{RoomTypeID: 2, Number: "102", Available: &no}); err != nil || r.Available {
		t.Errorf("maintenance room = %+v, %v", r, err)
	}

	for _, tt := range []struct {
		in    RoomInput
		field string
	}{
		{RoomInput{Number: "1"}, "room_type_id"},
		{RoomInput{RoomTypeID: 2, Number: " "}, "number"},
		{RoomInput{RoomTypeID: 2, Number: "12345678901234567"}, "number"},
	} {
		if _, err := s.CreateRoom(ctx, 1, tt.in); !isValidation(err, tt.field) {
			t.Errorf("%+v: got %v, want a validation error on %s", tt.in, err, tt.field)
		}
	}
}
