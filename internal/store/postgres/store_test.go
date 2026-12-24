package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/testutil/pgtest"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

// fixture creates a hotel and one room type in a fresh database.
func fixture(t *testing.T) (*Store, *pgxpool.Pool, domain.Hotel, domain.RoomType) {
	t.Helper()
	pool := pgtest.New(t)
	s := New(pool)
	ctx := t.Context()
	h, err := s.CreateHotel(ctx, domain.Hotel{Name: "Demo Inn", Timezone: "Asia/Kolkata", CheckinTime: domain.TimeOfDay{Hour: 14}})
	if err != nil {
		t.Fatal(err)
	}
	rt, err := s.CreateRoomType(ctx, domain.RoomType{
		HotelID: h.ID, Name: "Deluxe", PricePaise: 600_000, RefundPolicy: json.RawMessage(`{"name":"full"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	return s, pool, h, rt
}

func setReserved(t *testing.T, pool *pgxpool.Pool, rt int64, night domain.Date, n int) {
	t.Helper()
	_, err := pool.Exec(context.Background(),
		`UPDATE room_inventory SET total_reserved = $3 WHERE room_type_id = $1 AND stay_date = $2`,
		rt, night.Time(), n)
	if err != nil {
		t.Fatal(err)
	}
}

func TestHotelAndRoomType_RoundTrip(t *testing.T) {
	t.Parallel()
	s, _, h, rt := fixture(t)
	ctx := t.Context()

	gotH, err := s.Hotel(ctx, h.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotH.Name != "Demo Inn" || gotH.Timezone != "Asia/Kolkata" || gotH.CheckinTime != (domain.TimeOfDay{Hour: 14}) {
		t.Errorf("hotel = %+v", gotH)
	}

	gotRT, gotRTHotel, err := s.RoomType(ctx, rt.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotRT.PricePaise != 600_000 || gotRTHotel.ID != h.ID {
		t.Errorf("room type = %+v, hotel %d", gotRT, gotRTHotel.ID)
	}
	var policy map[string]any
	if err := json.Unmarshal(gotRT.RefundPolicy, &policy); err != nil || policy["name"] != "full" {
		t.Errorf("refund policy = %s (%v)", gotRT.RefundPolicy, err)
	}

	list, err := s.RoomTypesForHotel(ctx, h.ID)
	if err != nil || len(list) != 1 || list[0].ID != rt.ID {
		t.Errorf("RoomTypesForHotel = %+v, %v", list, err)
	}
}

func TestNotFound(t *testing.T) {
	t.Parallel()
	s, _, h, _ := fixture(t)
	ctx := t.Context()
	if _, err := s.Hotel(ctx, h.ID+1000); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("Hotel: %v", err)
	}
	if _, _, err := s.RoomType(ctx, 999_999); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("RoomType: %v", err)
	}
	_, err := s.CreateRoomType(ctx, domain.RoomType{HotelID: h.ID + 1000, Name: "X", RefundPolicy: json.RawMessage(`{}`)})
	if !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("CreateRoomType for a missing hotel: %v", err)
	}
	if _, err := s.UpsertSlots(ctx, 999_999, domain.NewDate(2026, 12, 24), domain.NewDate(2026, 12, 24), 1); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("UpsertSlots for a missing room type: %v", err)
	}
}

func TestUpsertSlots_CreatesResizesAndSkipsBelowReserved(t *testing.T) {
	t.Parallel()
	s, pool, h, rt := fixture(t)
	ctx := t.Context()
	first, last := domain.NewDate(2026, 12, 24), domain.NewDate(2026, 12, 26)

	written, err := s.UpsertSlots(ctx, rt.ID, first, last, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(written) != 3 || written[0] != first || written[2] != last {
		t.Fatalf("written = %v, want the 24th, 25th and 26th", written)
	}

	setReserved(t, pool, rt.ID, first.AddDays(1), 4) // the 25th has 4 rooms reserved

	// Shrink to 3: the 24th and 26th change, the 25th is skipped.
	written, err = s.UpsertSlots(ctx, rt.ID, first, last, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(written) != 2 || written[0] != first || written[1] != last {
		t.Errorf("written = %v, want the 24th and 26th only", written)
	}

	slots, err := s.SlotsForHotel(ctx, h.ID, first, last.AddDays(1))
	if err != nil {
		t.Fatal(err)
	}
	want := []struct {
		total, reserved int
		version         int64
	}{{3, 0, 1}, {5, 4, 0}, {3, 0, 1}}
	if len(slots) != 3 {
		t.Fatalf("slots = %+v", slots)
	}
	for i, w := range want {
		got := slots[i]
		if got.TotalInventory != w.total || got.TotalReserved != w.reserved || got.Version != w.version {
			t.Errorf("night %s = %+v, want total %d reserved %d version %d", got.Date, got, w.total, w.reserved, w.version)
		}
	}
}

func TestPatchSlot(t *testing.T) {
	t.Parallel()
	s, pool, _, rt := fixture(t)
	ctx := t.Context()
	night := domain.NewDate(2026, 12, 24)
	if _, err := s.UpsertSlots(ctx, rt.ID, night, night, 2); err != nil {
		t.Fatal(err)
	}

	prev, err := s.PatchSlot(ctx, rt.ID, night, 4)
	if err != nil || prev != 2 {
		t.Fatalf("grow: prev %d, err %v", prev, err)
	}

	setReserved(t, pool, rt.ID, night, 3)
	if _, err := s.PatchSlot(ctx, rt.ID, night, 2); !errors.Is(err, domain.ErrBelowReserved) {
		t.Errorf("shrink below reserved: %v", err)
	}
	if _, err := s.PatchSlot(ctx, rt.ID, night.AddDays(1), 2); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("missing night: %v", err)
	}
}

// Layer 3 (PLAN.md §0): whatever the code above does, the database refuses to
// reserve more rooms than exist.
func TestReservedBoundsConstraint(t *testing.T) {
	t.Parallel()
	s, pool, _, rt := fixture(t)
	ctx := t.Context()
	night := domain.NewDate(2026, 12, 24)
	if _, err := s.UpsertSlots(ctx, rt.ID, night, night, 1); err != nil {
		t.Fatal(err)
	}
	_, err := pool.Exec(ctx,
		`UPDATE room_inventory SET total_reserved = 2 WHERE room_type_id = $1 AND stay_date = $2`,
		rt.ID, night.Time())
	if !isCheckViolation(err, "reserved_bounds") {
		t.Errorf("want a reserved_bounds violation, got %v", err)
	}
}
