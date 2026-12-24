package inventory

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

// fakeStore is just enough of Store for the service's own logic. The SQL is
// tested against real Postgres in store/postgres.
type fakeStore struct {
	hotels    map[int64]domain.Hotel
	roomTypes []domain.RoomType
	slots     []domain.Slot
	upserted  []domain.Date // what UpsertSlots reports as written
	patchPrev int
	patchErr  error
}

func (f *fakeStore) CreateHotel(_ context.Context, h domain.Hotel) (domain.Hotel, error) {
	h.ID = int64(len(f.hotels) + 1)
	if f.hotels == nil {
		f.hotels = map[int64]domain.Hotel{}
	}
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

func (f *fakeStore) CreateRoomType(_ context.Context, rt domain.RoomType) (domain.RoomType, error) {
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

func (f *fakeStore) UpsertSlots(context.Context, int64, domain.Date, domain.Date, int) ([]domain.Date, error) {
	return f.upserted, nil
}

func (f *fakeStore) PatchSlot(context.Context, int64, domain.Date, int) (int, error) {
	return f.patchPrev, f.patchErr
}

func (f *fakeStore) SlotsForHotel(context.Context, int64, domain.Date, domain.Date) ([]domain.Slot, error) {
	return f.slots, nil
}

func isValidation(err error, field string) bool {
	var ve *domain.ValidationError
	return errors.As(err, &ve) && ve.Field == field
}

func TestCreateHotel_DefaultsAndValidation(t *testing.T) {
	t.Parallel()
	s := New(&fakeStore{})
	ctx := t.Context()

	h, err := s.CreateHotel(ctx, NewHotel{Name: "  Demo Inn "})
	if err != nil {
		t.Fatal(err)
	}
	if h.ID == 0 || h.Name != "Demo Inn" || h.Timezone != DefaultTimezone || h.CheckinTime != (domain.TimeOfDay{Hour: 14}) {
		t.Errorf("defaults: %+v", h)
	}

	for _, tt := range []struct {
		in    NewHotel
		field string
	}{
		{NewHotel{Name: ""}, "name"},
		{NewHotel{Name: "X", Timezone: "Mars/Olympus"}, "timezone"},
		{NewHotel{Name: "X", Timezone: "Local"}, "timezone"},
	} {
		if _, err := s.CreateHotel(ctx, tt.in); !isValidation(err, tt.field) {
			t.Errorf("%+v: got %v, want a validation error on %s", tt.in, err, tt.field)
		}
	}
}

func TestCreateRoomType_Validation(t *testing.T) {
	t.Parallel()
	s := New(&fakeStore{})
	ctx := t.Context()

	rt, err := s.CreateRoomType(ctx, NewRoomType{HotelID: 1, Name: "Deluxe", PricePaise: 600_000})
	if err != nil {
		t.Fatal(err)
	}
	if string(rt.RefundPolicy) != DefaultRefundPolicy {
		t.Errorf("default policy = %s", rt.RefundPolicy)
	}

	for _, tt := range []struct {
		in    NewRoomType
		field string
	}{
		{NewRoomType{Name: ""}, "name"},
		{NewRoomType{Name: "X", PricePaise: -1}, "price_paise"},
		{NewRoomType{Name: "X", RefundPolicy: json.RawMessage(`"full"`)}, "refund_policy"},
		{NewRoomType{Name: "X", RefundPolicy: json.RawMessage(`{"params":{}}`)}, "refund_policy.name"},
	} {
		if _, err := s.CreateRoomType(ctx, tt.in); !isValidation(err, tt.field) {
			t.Errorf("%+v: got %v, want a validation error on %s", tt.in, err, tt.field)
		}
	}
}

func TestCreateSlots_ReportsSkippedNights(t *testing.T) {
	t.Parallel()
	d24, d25, d26 := domain.NewDate(2026, 12, 24), domain.NewDate(2026, 12, 25), domain.NewDate(2026, 12, 26)
	s := New(&fakeStore{upserted: []domain.Date{d24, d26}})

	res, err := s.CreateSlots(t.Context(), 1, d24, d26, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Written) != 2 || len(res.Skipped) != 1 || res.Skipped[0] != d25 {
		t.Errorf("result = %+v, want the 25th skipped", res)
	}
}

func TestCreateSlots_Validation(t *testing.T) {
	t.Parallel()
	s := New(&fakeStore{})
	ctx := t.Context()
	d := domain.NewDate(2026, 12, 24)

	tests := []struct {
		name        string
		first, last domain.Date
		total       int
		field       string
	}{
		{"missing dates", domain.Date{}, d, 1, "from"},
		{"reversed", d, d.AddDays(-1), 1, "to"},
		{"too long", d, d.AddDays(MaxSlotRange), 1, "to"},
		{"negative", d, d, -1, "total_inventory"},
		{"too many", d, d, MaxInventory + 1, "total_inventory"},
	}
	for _, tt := range tests {
		if _, err := s.CreateSlots(ctx, 1, tt.first, tt.last, tt.total); !isValidation(err, tt.field) {
			t.Errorf("%s: got %v, want a validation error on %s", tt.name, err, tt.field)
		}
	}
	// Exactly MaxSlotRange nights is allowed.
	if _, err := s.CreateSlots(ctx, 1, d, d.AddDays(MaxSlotRange-1), 1); err != nil {
		t.Errorf("%d nights: %v", MaxSlotRange, err)
	}
}

func TestPatchSlot_GrewAndErrors(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := domain.NewDate(2026, 12, 24)

	res, err := New(&fakeStore{patchPrev: 2}).PatchSlot(ctx, 1, d, 4)
	if err != nil || !res.Grew() {
		t.Errorf("grow: %+v, %v", res, err)
	}
	res, err = New(&fakeStore{patchPrev: 4}).PatchSlot(ctx, 1, d, 2)
	if err != nil || res.Grew() {
		t.Errorf("shrink: %+v, %v", res, err)
	}
	_, err = New(&fakeStore{patchErr: domain.ErrBelowReserved}).PatchSlot(ctx, 1, d, 0)
	if !errors.Is(err, domain.ErrBelowReserved) {
		t.Errorf("below reserved: %v", err)
	}
}

func TestAvailability(t *testing.T) {
	t.Parallel()
	d24, d25 := domain.NewDate(2026, 12, 24), domain.NewDate(2026, 12, 25)
	store := &fakeStore{
		hotels: map[int64]domain.Hotel{7: {ID: 7, Name: "Demo Inn"}},
		roomTypes: []domain.RoomType{
			{ID: 42, HotelID: 7, Name: "Deluxe", PricePaise: 600_000},
			{ID: 43, HotelID: 7, Name: "Suite", PricePaise: 1_000_000},
			{ID: 44, HotelID: 7, Name: "Dorm", PricePaise: 100_000},
		},
		slots: []domain.Slot{
			// Deluxe: 0 free on the 24th, 2 on the 25th → 0 for the stay.
			{RoomTypeID: 42, Date: d24, TotalInventory: 3, TotalReserved: 3},
			{RoomTypeID: 42, Date: d25, TotalInventory: 3, TotalReserved: 1},
			// Suite: 2 and 1 free → 1.
			{RoomTypeID: 43, Date: d24, TotalInventory: 2},
			{RoomTypeID: 43, Date: d25, TotalInventory: 2, TotalReserved: 1},
			// Dorm: plenty on the 24th, no slot on the 25th → 0 (NOT_BOOKABLE).
			{RoomTypeID: 44, Date: d24, TotalInventory: 50},
		},
	}
	a, err := New(store).Availability(t.Context(), 7, d24, d25.AddDays(1), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(a.RoomTypes) != 3 {
		t.Fatalf("room types = %d", len(a.RoomTypes))
	}
	want := []struct {
		available int
		bookable  bool
		price     int64
	}{
		{0, false, 1_200_000},
		{1, true, 2_000_000},
		{0, false, 200_000},
	}
	for i, w := range want {
		got := a.RoomTypes[i]
		if got.Available != w.available || got.Bookable != w.bookable || got.TotalPricePaise != w.price {
			t.Errorf("%s: available %d bookable %v price %d; want %d %v %d",
				got.RoomType.Name, got.Available, got.Bookable, got.TotalPricePaise, w.available, w.bookable, w.price)
		}
		if len(got.Nights) != 2 {
			t.Errorf("%s: %d nights", got.RoomType.Name, len(got.Nights))
		}
	}
	if dorm := a.RoomTypes[2]; dorm.Nights[1].Exists {
		t.Error("dorm's 25th should be reported missing")
	}

	if _, err := New(store).Availability(t.Context(), 8, d24, d25, 1); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("missing hotel: %v", err)
	}
}

func TestAvailability_Validation(t *testing.T) {
	t.Parallel()
	s := New(&fakeStore{hotels: map[int64]domain.Hotel{1: {ID: 1}}})
	ctx := t.Context()
	d := domain.NewDate(2026, 12, 24)
	tests := []struct {
		in, out domain.Date
		rooms   int
		field   string
	}{
		{domain.Date{}, d, 1, "check_in"},
		{d, d, 1, "check_out"},
		{d, d.AddDays(domain.MaxNights + 1), 1, "check_out"},
		{d, d.AddDays(1), 0, "rooms"},
		{d, d.AddDays(1), domain.MaxRooms + 1, "rooms"},
	}
	for _, tt := range tests {
		if _, err := s.Availability(ctx, 1, tt.in, tt.out, tt.rooms); !isValidation(err, tt.field) {
			t.Errorf("%s→%s ×%d: got %v, want a validation error on %s", tt.in, tt.out, tt.rooms, err, tt.field)
		}
	}
}
