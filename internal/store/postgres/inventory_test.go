package postgres

import (
	"errors"
	"testing"
	"time"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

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
		if got.TotalInventory != w.total || got.TotalReserved != w.reserved || got.Version != w.version || got.HotelID != h.ID {
			t.Errorf("night %s = %+v, want total %d reserved %d version %d", got.Date, got, w.total, w.reserved, w.version)
		}
	}
}

// Slots copy the hotel's overbooking, and resizing measures against capacity,
// not the bare room count.
func TestUpsertSlots_Overbooking(t *testing.T) {
	t.Parallel()
	s, pool, h, rt := fixture(t)
	ctx := t.Context()
	night := domain.NewDate(2027, 1, 5)
	h.OverbookingPct = 10
	if _, err := s.UpdateHotel(ctx, h, night); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertSlots(ctx, rt.ID, night, night, 10); err != nil {
		t.Fatal(err)
	}
	setReserved(t, pool, rt.ID, night, 11) // capacity 11

	// 10 rooms at 10% still hold 11: allowed. 9 rooms hold 9: skipped.
	if written, err := s.UpsertSlots(ctx, rt.ID, night, night, 10); err != nil || len(written) != 1 {
		t.Errorf("resize to the same capacity = %v, %v", written, err)
	}
	if written, err := s.UpsertSlots(ctx, rt.ID, night, night, 9); err != nil || len(written) != 0 {
		t.Errorf("resize below the reserved = %v, %v; want it skipped", written, err)
	}
	slots, err := s.SlotsForHotel(ctx, h.ID, night, night.AddDays(1))
	if err != nil || len(slots) != 1 {
		t.Fatalf("slots = %+v, %v", slots, err)
	}
	if sl := slots[0]; sl.OverbookingPct != 10 || sl.Capacity() != 11 || sl.Available() != 0 {
		t.Errorf("slot = %+v", sl)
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

// F13: whatever the code above does, the database refuses to reserve more than
// the capacity, overbooking included.
func TestReservedBoundsConstraint(t *testing.T) {
	t.Parallel()
	s, pool, h, rt := fixture(t)
	ctx := t.Context()
	night := domain.NewDate(2026, 12, 24)
	if _, err := s.UpsertSlots(ctx, rt.ID, night, night, 1); err != nil {
		t.Fatal(err)
	}
	reserve := func(n int) error {
		_, err := pool.Exec(ctx,
			`UPDATE room_inventory SET total_reserved = $3 WHERE room_type_id = $1 AND stay_date = $2`,
			rt.ID, night.Time(), n)
		return err
	}
	if err := reserve(2); !isCheckViolation(err, "reserved_bounds") {
		t.Errorf("2 of 1 room: want a reserved_bounds violation, got %v", err)
	}

	h.OverbookingPct = 10
	if _, err := s.UpdateHotel(ctx, h, night); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertSlots(ctx, rt.ID, night, night, 10); err != nil {
		t.Fatal(err)
	}
	if err := reserve(11); err != nil {
		t.Errorf("11 of 10 rooms at 10%%: %v", err)
	}
	if err := reserve(12); !isCheckViolation(err, "reserved_bounds") {
		t.Errorf("12 of 10 rooms at 10%%: want a reserved_bounds violation, got %v", err)
	}
}

// F3: the window job creates the missing nights from each hotel's today, sized
// to its available rooms, and leaves existing slots alone.
func TestFillWindow(t *testing.T) {
	t.Parallel()
	s, _, h, rt := fixture(t)
	ctx := t.Context()

	// Two available rooms and one under maintenance.
	for _, r := range []domain.Room{
		{Number: "101", Available: true}, {Number: "102", Available: true}, {Number: "103", Available: false},
	} {
		r.HotelID, r.RoomTypeID = h.ID, rt.ID
		if _, err := s.CreateRoom(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	// A second room type with no rooms gets no slots.
	if _, err := s.CreateRoomType(ctx, domain.RoomType{HotelID: h.ID, Name: "Empty", RefundPolicy: []byte(`{"name":"full"}`)}); err != nil {
		t.Fatal(err)
	}

	// 20:00 UTC on the 9th is 01:30 on the 10th in Kolkata: today is the 10th.
	now := time.Date(2027, 3, 9, 20, 0, 0, 0, time.UTC)
	today := domain.NewDate(2027, 3, 10)
	if _, err := s.UpsertSlots(ctx, rt.ID, today.AddDays(1), today.AddDays(1), 7); err != nil {
		t.Fatal(err)
	}

	n, err := s.FillWindow(ctx, now, 5)
	if err != nil {
		t.Fatal(err)
	}
	if n != 4 {
		t.Errorf("created %d slots, want 4 (5 nights, 1 already there)", n)
	}
	slots, err := s.SlotsForHotel(ctx, h.ID, today.AddDays(-1), today.AddDays(6))
	if err != nil {
		t.Fatal(err)
	}
	if len(slots) != 5 || slots[0].Date != today || slots[4].Date != today.AddDays(4) {
		t.Fatalf("slots = %+v, want the 10th to the 14th", slots)
	}
	for _, sl := range slots {
		want := 2
		if sl.Date == today.AddDays(1) {
			want = 7 // the admin's slot survives
		}
		if sl.TotalInventory != want {
			t.Errorf("night %s inventory = %d, want %d", sl.Date, sl.TotalInventory, want)
		}
	}

	// Run again: nothing new.
	if n, err := s.FillWindow(ctx, now, 5); err != nil || n != 0 {
		t.Errorf("second run created %d, %v; want 0", n, err)
	}
}
