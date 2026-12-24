package inventory

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/platform/clock"
)

// fakeStore is just enough of Store for the service's own logic. The SQL is
// tested against real Postgres in store/postgres.
type fakeStore struct {
	hotels    map[int64]domain.Hotel
	roomTypes []domain.RoomType
	slots     []domain.Slot
	prices    map[int64][]domain.Rate
	upserted  []domain.Date // what UpsertSlots reports as written
	patchPrev int
	patchErr  error

	windowNow  time.Time // what FillWindow was given
	windowDays int
	slotReads  int // SlotsForHotel calls
}

func (f *fakeStore) Hotel(_ context.Context, id int64) (domain.Hotel, error) {
	h, ok := f.hotels[id]
	if !ok {
		return domain.Hotel{}, domain.ErrNotFound
	}
	return h, nil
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
	f.slotReads++
	return f.slots, nil
}

func (f *fakeStore) NightlyPricesForHotel(context.Context, int64, domain.Date, domain.Date) (map[int64][]domain.Rate, error) {
	return f.prices, nil
}

func (f *fakeStore) FillWindow(_ context.Context, now time.Time, days int) (int64, error) {
	f.windowNow, f.windowDays = now, days
	return int64(days), nil
}

func isValidation(err error, field string) bool {
	var ve *domain.ValidationError
	return errors.As(err, &ve) && ve.Field == field
}

var t0 = time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)

func newService(f *fakeStore) *Service { return New(f, clock.NewManual(t0), DefaultWindowDays) }

// withRoomType is a store holding hotel 7 and its room type 1.
func withRoomType() *fakeStore {
	return &fakeStore{
		hotels:    map[int64]domain.Hotel{7: {ID: 7}},
		roomTypes: []domain.RoomType{{ID: 1, HotelID: 7}},
	}
}

func TestCreateSlots_ReportsSkippedNights(t *testing.T) {
	t.Parallel()
	d24, d25, d26 := domain.NewDate(2026, 12, 24), domain.NewDate(2026, 12, 25), domain.NewDate(2026, 12, 26)
	f := withRoomType()
	f.upserted = []domain.Date{d24, d26}

	res, err := newService(f).CreateSlots(t.Context(), 1, d24, d26, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Written) != 2 || len(res.Skipped) != 1 || res.Skipped[0] != d25 {
		t.Errorf("result = %+v, want the 25th skipped", res)
	}
	if _, err := newService(f).CreateSlots(t.Context(), 2, d24, d26, 3); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("missing room type: %v", err)
	}
}

func TestCreateSlots_Validation(t *testing.T) {
	t.Parallel()
	s := newService(withRoomType())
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

	res, err := newService(&fakeStore{patchPrev: 2}).PatchSlot(ctx, 1, d, 4)
	if err != nil || !res.Grew() {
		t.Errorf("grow: %+v, %v", res, err)
	}
	res, err = newService(&fakeStore{patchPrev: 4}).PatchSlot(ctx, 1, d, 2)
	if err != nil || res.Grew() {
		t.Errorf("shrink: %+v, %v", res, err)
	}
	_, err = newService(&fakeStore{patchErr: domain.ErrBelowReserved}).PatchSlot(ctx, 1, d, 0)
	if !errors.Is(err, domain.ErrBelowReserved) {
		t.Errorf("below reserved: %v", err)
	}
}

func TestPatchSlot_GrowCallsTheHookOnlyWhenItGrew(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := domain.NewDate(2026, 12, 24)

	type call struct {
		rt       int64
		from, to domain.Date
	}
	var calls []call
	hook := WithOnGrow(func(_ context.Context, rt int64, from, to domain.Date) {
		calls = append(calls, call{rt, from, to})
	})

	if _, err := New(&fakeStore{patchPrev: 2}, clock.NewManual(t0), DefaultWindowDays, hook).PatchSlot(ctx, 7, d, 4); err != nil {
		t.Fatal(err)
	}
	if _, err := New(&fakeStore{patchPrev: 4}, clock.NewManual(t0), DefaultWindowDays, hook).PatchSlot(ctx, 7, d, 4); err != nil {
		t.Fatal(err)
	}
	_, _ = New(&fakeStore{patchErr: domain.ErrBelowReserved}, clock.NewManual(t0), DefaultWindowDays, hook).PatchSlot(ctx, 7, d, 9)

	want := []call{{7, d, d.AddDays(1)}}
	if len(calls) != 1 || calls[0] != want[0] {
		t.Errorf("hook calls = %+v, want %+v", calls, want)
	}
}

func TestFillWindow_PassesTheClockAndWindow(t *testing.T) {
	t.Parallel()
	f := &fakeStore{}
	n, err := newService(f).FillWindow(t.Context())
	if err != nil || n != DefaultWindowDays {
		t.Errorf("FillWindow = %d, %v", n, err)
	}
	if !f.windowNow.Equal(t0) || f.windowDays != DefaultWindowDays {
		t.Errorf("store got (%s, %d), want (%s, %d)", f.windowNow, f.windowDays, t0, DefaultWindowDays)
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
			{ID: 45, HotelID: 7, Name: "Overbooked", PricePaise: 500_000},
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
			// Overbooked: 10 rooms at 10% hold 11; 10 reserved leaves 1.
			{RoomTypeID: 45, Date: d24, TotalInventory: 10, TotalReserved: 10, OverbookingPct: 10},
			{RoomTypeID: 45, Date: d25, TotalInventory: 10, TotalReserved: 10, OverbookingPct: 10},
		},
		prices: map[int64][]domain.Rate{
			// The Suite's 25th has its own rate; every other night costs the base.
			43: {{Date: d24, PricePaise: 1_000_000}, {Date: d25, PricePaise: 1_500_000}},
		},
	}
	a, err := newService(store).Availability(t.Context(), 7, d24, d25.AddDays(1), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(a.RoomTypes) != 4 {
		t.Fatalf("room types = %d", len(a.RoomTypes))
	}
	want := []struct {
		available int
		bookable  bool
		price     int64
	}{
		{0, false, 1_200_000},
		{1, true, 2_500_000},
		{0, false, 200_000},
		{1, true, 1_000_000},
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
	if n := a.RoomTypes[3].Nights[0]; n.Capacity != 11 || n.Available != 1 {
		t.Errorf("overbooked night = %+v, want capacity 11, 1 free", n)
	}
	if n := a.RoomTypes[1].Nights[1]; n.PricePaise != 1_500_000 {
		t.Errorf("suite's 25th price = %d, want its own rate", n.PricePaise)
	}

	if _, err := newService(store).Availability(t.Context(), 8, d24, d25, 1); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("missing hotel: %v", err)
	}
}

func TestAvailability_Validation(t *testing.T) {
	t.Parallel()
	s := newService(&fakeStore{hotels: map[int64]domain.Hotel{1: {ID: 1}}})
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

// fakeCache answers from slots if complete, and records fills.
type fakeCache struct {
	slots    []domain.Slot
	complete bool
	err      error
	filled   []domain.Slot
}

func (c *fakeCache) Slots(context.Context, int64, []int64, domain.Date, domain.Date) ([]domain.Slot, bool, error) {
	return c.slots, c.complete, c.err
}

func (c *fakeCache) Fill(_ context.Context, slots []domain.Slot) error {
	c.filled = append(c.filled, slots...)
	return nil
}

func TestAvailability_Cache(t *testing.T) {
	t.Parallel()
	d := domain.NewDate(2026, 12, 24)
	db := []domain.Slot{{HotelID: 7, RoomTypeID: 42, Date: d, TotalInventory: 3, TotalReserved: 1, Version: 4}}
	cached := []domain.Slot{{HotelID: 7, RoomTypeID: 42, Date: d, TotalInventory: 3, TotalReserved: 3, Version: 5}}
	newStore := func() *fakeStore {
		return &fakeStore{
			hotels:    map[int64]domain.Hotel{7: {ID: 7}},
			roomTypes: []domain.RoomType{{ID: 42, HotelID: 7, PricePaise: 100}},
			slots:     db,
		}
	}
	avail := func(t *testing.T, f *fakeStore, c *fakeCache) int {
		t.Helper()
		a, err := New(f, clock.NewManual(t0), DefaultWindowDays, WithCache(c, nil)).Availability(t.Context(), 7, d, d.AddDays(1), 1)
		if err != nil {
			t.Fatal(err)
		}
		return a.RoomTypes[0].Available
	}

	t.Run("hit", func(t *testing.T) {
		f, c := newStore(), &fakeCache{slots: cached, complete: true}
		if got := avail(t, f, c); got != 0 || f.slotReads != 0 || len(c.filled) != 0 {
			t.Errorf("available %d, %d Postgres reads, %d fills; want the cache's 0, no reads", got, f.slotReads, len(c.filled))
		}
	})
	t.Run("miss fills", func(t *testing.T) {
		f, c := newStore(), &fakeCache{}
		if got := avail(t, f, c); got != 2 || f.slotReads != 1 || len(c.filled) != 1 || c.filled[0].Version != 4 {
			t.Errorf("available %d, %d reads, filled %+v; want Postgres's 2, then a fill", got, f.slotReads, c.filled)
		}
	})
	t.Run("redis down", func(t *testing.T) {
		f, c := newStore(), &fakeCache{err: errors.New("dial tcp: connection refused")}
		if got := avail(t, f, c); got != 2 || f.slotReads != 1 {
			t.Errorf("available %d, %d reads; want Postgres's answer", got, f.slotReads)
		}
	})
}
