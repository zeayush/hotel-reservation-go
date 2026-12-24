package postgres

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

func newEntry(rt domain.RoomType, guest string, in, out domain.Date) domain.WaitlistEntry {
	return domain.WaitlistEntry{
		ID: uuid.Must(uuid.NewV7()), HotelID: rt.HotelID, RoomTypeID: rt.ID, CheckIn: in, CheckOut: out, Rooms: 1,
		GuestID: guest, Guest: domain.Guest{Name: "Guest " + guest, Email: guest + "@example.com"}, Status: domain.WaitlistWaiting,
	}
}

func insertEntry(t *testing.T, s *Store, e domain.WaitlistEntry) (domain.WaitlistEntry, bool) {
	t.Helper()
	var (
		got domain.WaitlistEntry
		ok  bool
	)
	err := s.WithTx(t.Context(), func(tx *Tx) error {
		var err error
		got, ok, err = tx.InsertWaitlistEntry(t.Context(), e)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return got, ok
}

func TestWaitlist_InsertOneLiveEntryPerStay(t *testing.T) {
	t.Parallel()
	s, _, _, rt := fixture(t)
	ctx := t.Context()
	in, out := night1, night1.AddDays(2)

	a, ok := insertEntry(t, s, newEntry(rt, "u_1", in, out))
	if !ok || a.Status != domain.WaitlistWaiting || a.CreatedAt.IsZero() || a.Guest.Email != "u_1@example.com" {
		t.Fatalf("insert = %+v, %v", a, ok)
	}
	if _, ok := insertEntry(t, s, newEntry(rt, "u_1", in, out)); ok {
		t.Error("a second live entry for the same stay was inserted")
	}
	got, err := s.ActiveWaitlistEntry(ctx, "u_1", rt.ID, in, out)
	if err != nil || got.ID != a.ID {
		t.Errorf("active = %+v, %v", got, err)
	}

	left, ok, err := s.LeaveWaiting(ctx, a.ID)
	if err != nil || !ok || left.Status != domain.WaitlistCanceled {
		t.Fatalf("leave = %+v, %v, %v", left, ok, err)
	}
	if _, ok, _ := s.LeaveWaiting(ctx, a.ID); ok {
		t.Error("left twice")
	}
	if _, err := s.ActiveWaitlistEntry(ctx, "u_1", rt.ID, in, out); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("active after leaving = %v, want ErrNotFound", err)
	}
	// Ended entries don't count: the guest may join again.
	if _, ok := insertEntry(t, s, newEntry(rt, "u_1", in, out)); !ok {
		t.Error("rejoining after leaving was refused")
	}
}

func TestWaitlist_WaitingEntriesFIFOAndOverlap(t *testing.T) {
	t.Parallel()
	s, _, _, rt := fixture(t)
	ctx := t.Context()
	first, _ := insertEntry(t, s, newEntry(rt, "u_1", night1, night1.AddDays(2)))
	time.Sleep(2 * time.Millisecond) // created_at orders the queue
	second, _ := insertEntry(t, s, newEntry(rt, "u_2", night1.AddDays(1), night1.AddDays(3)))
	insertEntry(t, s, newEntry(rt, "u_3", night1.AddDays(5), night1.AddDays(6))) // no overlap

	got, err := s.WaitingEntries(ctx, rt.ID, night1.AddDays(1), night1.AddDays(2), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != first.ID || got[1].ID != second.ID {
		t.Errorf("waiting = %v, want u_1 then u_2", ids(got))
	}
	if got, _ := s.WaitingEntries(ctx, rt.ID, night1, night1.AddDays(6), 1); len(got) != 1 || got[0].ID != first.ID {
		t.Errorf("limit 1 = %v", ids(got))
	}

	demand, err := s.WaitlistDemand(ctx)
	if err != nil || len(demand) != 1 || demand[0].RoomTypeID != rt.ID ||
		demand[0].From != night1 || demand[0].To != night1.AddDays(6) {
		t.Errorf("demand = %+v, %v", demand, err)
	}

	if err := s.ExpireWaiting(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	if e, _ := s.WaitlistEntry(ctx, first.ID); e.Status != domain.WaitlistExpired {
		t.Errorf("expired entry = %s", e.Status)
	}
}

func TestWaitlist_OfferMovesWithItsHold(t *testing.T) {
	t.Parallel()
	s, _, _, rt := fixture(t)
	ctx := t.Context()
	e, _ := insertEntry(t, s, newEntry(rt, "u_1", night1, night1.AddDays(2)))
	r := held(t, s, newReservation(rt, "u_9", "k"), 10*time.Minute)

	mark := func() bool {
		var ok bool
		if err := s.WithTx(ctx, func(tx *Tx) error {
			var err error
			ok, err = tx.MarkOffered(ctx, e.ID, r.ID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if !mark() {
		t.Fatal("MarkOffered on a WAITING entry = false")
	}
	if mark() {
		t.Error("MarkOffered twice")
	}
	got, err := s.WaitlistEntry(ctx, e.ID)
	if err != nil || got.Status != domain.WaitlistOffered || got.OfferedReservationID != r.ID {
		t.Fatalf("offered = %+v, %v", got, err)
	}
	if _, ok, _ := s.LeaveWaiting(ctx, e.ID); ok {
		t.Error("LeaveWaiting moved an OFFERED entry")
	}

	end := func(to domain.WaitlistStatus) {
		if err := s.WithTx(ctx, func(tx *Tx) error { return tx.EndOffer(ctx, e.ID, to) }); err != nil {
			t.Fatal(err)
		}
	}
	end(domain.WaitlistFulfilled)
	end(domain.WaitlistCanceled) // no longer OFFERED: left alone
	if got, _ := s.WaitlistEntry(ctx, e.ID); got.Status != domain.WaitlistFulfilled {
		t.Errorf("after EndOffer = %s, want FULFILLED", got.Status)
	}
}

func ids(es []domain.WaitlistEntry) []string {
	out := make([]string, len(es))
	for i, e := range es {
		out[i] = e.GuestID
	}
	return out
}
