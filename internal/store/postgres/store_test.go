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

// fixture creates a hotel with no overbooking and one room type in a fresh
// database.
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
	if gotH.Name != "Demo Inn" || gotH.Timezone != "Asia/Kolkata" || gotH.CheckinTime != (domain.TimeOfDay{Hour: 14}) ||
		gotH.OverbookingPct != 0 || gotH.UpdatedAt.IsZero() {
		t.Errorf("hotel = %+v", gotH)
	}

	gotRT, gotRTHotel, err := s.RoomType(ctx, rt.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotRT.PricePaise != 600_000 || gotRTHotel.ID != h.ID || gotRTHotel.Timezone != "Asia/Kolkata" {
		t.Errorf("room type = %+v, hotel %+v", gotRT, gotRTHotel)
	}
	var policy map[string]any
	if err := json.Unmarshal(gotRT.RefundPolicy, &policy); err != nil || policy["name"] != "full" {
		t.Errorf("refund policy = %s (%v)", gotRT.RefundPolicy, err)
	}

	list, err := s.RoomTypesForHotel(ctx, h.ID)
	if err != nil || len(list) != 1 || list[0].ID != rt.ID {
		t.Errorf("RoomTypesForHotel = %+v, %v", list, err)
	}
	hotels, err := s.Hotels(ctx)
	if err != nil || len(hotels) != 1 || hotels[0].ID != h.ID {
		t.Errorf("Hotels = %+v, %v", hotels, err)
	}
}

func TestUpdateRoomType(t *testing.T) {
	t.Parallel()
	s, _, _, rt := fixture(t)
	ctx := t.Context()
	rt.Name, rt.PricePaise, rt.RefundPolicy = "Suite", 900_000, json.RawMessage(`{"name":"none"}`)
	got, err := s.UpdateRoomType(ctx, rt)
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "Suite" || got.PricePaise != 900_000 || string(got.RefundPolicy) != `{"name": "none"}` {
		t.Errorf("updated = %+v", got)
	}
	rt.ID = 999_999
	if _, err := s.UpdateRoomType(ctx, rt); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("missing room type: %v", err)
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
	// A missing room type writes no slots; the service reports the 404.
	written, err := s.UpsertSlots(ctx, 999_999, domain.NewDate(2026, 12, 24), domain.NewDate(2026, 12, 24), 1)
	if err != nil || len(written) != 0 {
		t.Errorf("UpsertSlots for a missing room type = %v, %v", written, err)
	}
}

// F8: a deleted hotel takes its room types with it, everywhere they're read.
func TestSoftDelete_HotelHidesItsRoomTypes(t *testing.T) {
	t.Parallel()
	s, _, h, rt := fixture(t)
	ctx := t.Context()

	if err := s.DeleteHotel(ctx, h.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteHotel(ctx, h.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("second delete: %v, want ErrNotFound", err)
	}
	if _, err := s.Hotel(ctx, h.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("Hotel after delete: %v", err)
	}
	if _, _, err := s.RoomType(ctx, rt.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("RoomType of a deleted hotel: %v", err)
	}
	if hotels, err := s.Hotels(ctx); err != nil || len(hotels) != 0 {
		t.Errorf("Hotels after delete = %+v, %v", hotels, err)
	}
	_, err := s.CreateRoomType(ctx, domain.RoomType{HotelID: h.ID, Name: "X", RefundPolicy: json.RawMessage(`{}`)})
	if !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("CreateRoomType in a deleted hotel: %v", err)
	}
	// The row is still there.
	var deleted bool
	if err := s.pool.QueryRow(ctx, `SELECT deleted_at IS NOT NULL FROM hotels WHERE id = $1`, h.ID).Scan(&deleted); err != nil || !deleted {
		t.Errorf("hotel row: deleted = %v, %v", deleted, err)
	}
}

func TestSoftDelete_RoomType(t *testing.T) {
	t.Parallel()
	s, _, h, rt := fixture(t)
	ctx := t.Context()
	if err := s.DeleteRoomType(ctx, rt.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.RoomType(ctx, rt.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("RoomType after delete: %v", err)
	}
	if list, err := s.RoomTypesForHotel(ctx, h.ID); err != nil || len(list) != 0 {
		t.Errorf("RoomTypesForHotel after delete = %+v, %v", list, err)
	}
	if err := s.DeleteRoomType(ctx, rt.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("second delete: %v", err)
	}
}

// F6: changing the hotel's overbooking moves its slots from today on, and
// leaves earlier nights alone.
func TestUpdateHotel_OverbookingReachesFutureSlots(t *testing.T) {
	t.Parallel()
	s, _, h, rt := fixture(t)
	ctx := t.Context()
	today := domain.NewDate(2027, 3, 10)
	if _, err := s.UpsertSlots(ctx, rt.ID, today.AddDays(-1), today.AddDays(1), 10); err != nil {
		t.Fatal(err)
	}

	h.Name, h.OverbookingPct = "Demo Inn 2", 10
	got, err := s.UpdateHotel(ctx, h, today)
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "Demo Inn 2" || got.OverbookingPct != 10 {
		t.Errorf("updated = %+v", got)
	}
	slots, err := s.SlotsForHotel(ctx, h.ID, today.AddDays(-1), today.AddDays(2))
	if err != nil || len(slots) != 3 {
		t.Fatalf("slots = %+v, %v", slots, err)
	}
	for i, want := range []int{0, 10, 10} {
		if slots[i].OverbookingPct != want {
			t.Errorf("night %s overbooking = %d, want %d", slots[i].Date, slots[i].OverbookingPct, want)
		}
	}
	if slots[1].Version != 1 || slots[0].Version != 0 {
		t.Errorf("versions = %d, %d; a changed slot must bump its version", slots[0].Version, slots[1].Version)
	}
}

func TestUpdateHotel_BelowReservedChangesNothing(t *testing.T) {
	t.Parallel()
	s, pool, h, rt := fixture(t)
	ctx := t.Context()
	today := domain.NewDate(2027, 3, 10)

	h.OverbookingPct = 10
	if _, err := s.UpdateHotel(ctx, h, today); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertSlots(ctx, rt.ID, today, today, 10); err != nil {
		t.Fatal(err)
	}
	setReserved(t, pool, rt.ID, today, 11) // the overbooked room is sold

	h.Name, h.OverbookingPct = "Renamed", 0
	if _, err := s.UpdateHotel(ctx, h, today); !errors.Is(err, domain.ErrBelowReserved) {
		t.Fatalf("UpdateHotel = %v, want ErrBelowReserved", err)
	}
	got, err := s.Hotel(ctx, h.ID)
	if err != nil || got.Name != "Demo Inn" || got.OverbookingPct != 10 {
		t.Errorf("hotel after a refused update = %+v, %v; want it unchanged", got, err)
	}
}
