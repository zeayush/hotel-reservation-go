package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

var night1 = domain.NewDate(2026, 12, 24)

func newReservation(rt domain.RoomType, guest, key string) domain.Reservation {
	return domain.Reservation{
		ID:             uuid.Must(uuid.NewV7()),
		HotelID:        rt.HotelID,
		RoomTypeID:     rt.ID,
		CheckIn:        night1,
		CheckOut:       night1.AddDays(2),
		Rooms:          1,
		GuestID:        guest,
		Guest:          domain.Guest{Name: "Test Guest", Email: "guest@example.com"},
		Status:         domain.StatusPending,
		AmountPaise:    1_200_000,
		Currency:       "INR",
		IdempotencyKey: key,
		RequestHash:    []byte{1, 2, 3},
		Source:         domain.SourceDirect,
	}
}

// begin opens a transaction the test controls directly, so two of them can be
// interleaved.
func begin(t *testing.T, pool *pgxpool.Pool) *Tx {
	t.Helper()
	tx, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	return &Tx{tx: tx}
}

func TestInsertReservation_RoundTrip(t *testing.T) {
	t.Parallel()
	s, _, _, rt := fixture(t)
	ctx := t.Context()
	in := newReservation(rt, "u_1", "k1")

	var got domain.Reservation
	err := s.WithTx(ctx, func(tx *Tx) error {
		var inserted bool
		var err error
		got, inserted, err = tx.InsertReservation(ctx, in, 10*time.Minute)
		if err == nil && !inserted {
			t.Error("inserted = false for a new key")
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != in.ID || got.Status != domain.StatusPending || got.CheckOut != in.CheckOut ||
		got.Guest.Email != "guest@example.com" || got.Guest.Phone != "" || got.WaitlistEntryID != uuid.Nil ||
		got.HotelID != in.HotelID || !got.PaidAt.IsZero() || got.CancelReason != "" || got.RefundPaise != 0 {
		t.Errorf("stored = %+v", got)
	}
	// hold_expires_at is the database's now() + TTL.
	if d := time.Until(got.HoldExpiresAt); d < 9*time.Minute || d > 11*time.Minute {
		t.Errorf("hold expires in %v, want about 10m", d)
	}

	byKey, err := s.ReservationByKey(ctx, "u_1", "k1")
	if err != nil || byKey.ID != in.ID || string(byKey.RequestHash) != string(in.RequestHash) {
		t.Errorf("ReservationByKey = %+v, %v", byKey, err)
	}
	if _, err := s.ReservationByKey(ctx, "u_2", "k1"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("another guest's key: %v, want ErrNotFound", err)
	}
	if _, err := s.Reservation(ctx, uuid.Must(uuid.NewV7())); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("unknown id: %v, want ErrNotFound", err)
	}
}

// Idempotency at the store level: a second insert with the same key blocks on the
// first's uncommitted row, then returns no row once the first commits.
func TestInsertReservation_SameKeyWaitsForFirstCommit(t *testing.T) {
	t.Parallel()
	_, pool, _, rt := fixture(t)
	ctx := t.Context()

	first := begin(t, pool)
	if _, ok, err := first.InsertReservation(ctx, newReservation(rt, "u_1", "k"), time.Minute); err != nil || !ok {
		t.Fatalf("first insert: %v, %v", ok, err)
	}

	second := begin(t, pool)
	type result struct {
		inserted bool
		err      error
	}
	done := make(chan result, 1)
	go func() {
		_, ok, err := second.InsertReservation(ctx, newReservation(rt, "u_1", "k"), time.Minute)
		done <- result{ok, err}
	}()

	select {
	case r := <-done:
		t.Fatalf("second insert returned (%v, %v) while the first was uncommitted; want it to block", r.inserted, r.err)
	case <-time.After(200 * time.Millisecond):
	}
	if err := first.tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-done:
		if r.err != nil || r.inserted {
			t.Errorf("second insert after commit = (%v, %v), want (false, nil)", r.inserted, r.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second insert still blocked after the first committed")
	}
}

// If the first transaction rolls back, the waiting insert goes ahead.
func TestInsertReservation_SameKeyAfterFirstRollback(t *testing.T) {
	t.Parallel()
	_, pool, _, rt := fixture(t)
	ctx := t.Context()

	first := begin(t, pool)
	if _, ok, err := first.InsertReservation(ctx, newReservation(rt, "u_1", "k"), time.Minute); err != nil || !ok {
		t.Fatalf("first insert: %v, %v", ok, err)
	}
	second := begin(t, pool)
	done := make(chan bool, 1)
	go func() {
		_, ok, err := second.InsertReservation(ctx, newReservation(rt, "u_1", "k"), time.Minute)
		if err != nil {
			t.Error(err)
		}
		done <- ok
	}()
	time.Sleep(100 * time.Millisecond)
	if err := first.tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case ok := <-done:
		if !ok {
			t.Error("second insert after the first rolled back: inserted = false, want true")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second insert still blocked after the first rolled back")
	}
}

func TestReserveSlots(t *testing.T) {
	t.Parallel()
	s, pool, _, rt := fixture(t)
	ctx := t.Context()
	nights := domain.Nights(night1, night1.AddDays(3))
	if _, err := s.UpsertSlots(ctx, rt.ID, nights[0], nights[2], 2); err != nil {
		t.Fatal(err)
	}

	read := func(tx *Tx) ([]domain.Date, []int64) {
		slots, err := tx.ReadSlots(ctx, rt.ID, nights[0], nights[2].AddDays(1))
		if err != nil || len(slots) != 3 {
			t.Fatalf("ReadSlots = %+v, %v", slots, err)
		}
		dates, versions := make([]domain.Date, 3), make([]int64, 3)
		for i, sl := range slots {
			dates[i], versions[i] = sl.Date, sl.Version
		}
		return dates, versions
	}

	t.Run("current versions reserve every night", func(t *testing.T) {
		tx := begin(t, pool)
		dates, versions := read(tx)
		n, err := tx.ReserveSlots(ctx, rt.ID, dates, versions, 1)
		if err != nil || n != 3 {
			t.Fatalf("ReserveSlots = %d, %v, want 3", n, err)
		}
		if err := tx.tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("a stale version on one night is a short count", func(t *testing.T) {
		tx := begin(t, pool)
		dates, versions := read(tx)
		versions[1]-- // the 25th was changed since it was read
		n, err := tx.ReserveSlots(ctx, rt.ID, dates, versions, 1)
		if err != nil || n != 2 {
			t.Fatalf("ReserveSlots = %d, %v, want 2 (the caller must roll back)", n, err)
		}
		_ = tx.tx.Rollback(ctx)
		// After the rollback nothing changed.
		slots, err := s.SlotsForHotel(ctx, rt.HotelID, nights[0], nights[2].AddDays(1))
		if err != nil {
			t.Fatal(err)
		}
		for _, sl := range slots {
			if sl.TotalReserved != 1 {
				t.Errorf("night %s reserved = %d after rollback, want 1", sl.Date, sl.TotalReserved)
			}
		}
	})

	t.Run("rooms beyond inventory match nothing", func(t *testing.T) {
		tx := begin(t, pool)
		dates, versions := read(tx)
		n, err := tx.ReserveSlots(ctx, rt.ID, dates, versions, 2) // 1 reserved + 2 > 2
		if err != nil || n != 0 {
			t.Errorf("ReserveSlots = %d, %v, want 0", n, err)
		}
	})
}

func TestReservationsForGuest(t *testing.T) {
	t.Parallel()
	s, _, _, rt := fixture(t)
	ctx := t.Context()
	var ids []uuid.UUID
	for _, key := range []string{"a", "b", "c"} {
		r := newReservation(rt, "u_1", key)
		ids = append(ids, r.ID)
		if err := s.WithTx(ctx, func(tx *Tx) error {
			_, _, err := tx.InsertReservation(ctx, r, time.Minute)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.ReservationsForGuest(ctx, "u_1", 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != ids[2] || got[1].ID != ids[1] {
		t.Errorf("ReservationsForGuest = %d rows, want the 2 newest, newest first", len(got))
	}
	if other, err := s.ReservationsForGuest(ctx, "u_2", 10); err != nil || len(other) != 0 {
		t.Errorf("another guest's list = %d rows, %v", len(other), err)
	}
}
