package booking

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/payment"
)

// rowJSON is every column of reservation id in table, or "" if it isn't there.
func (e *env) rowJSON(t *testing.T, table string, id uuid.UUID) string {
	t.Helper()
	var s string
	err := e.pool.QueryRow(t.Context(),
		`SELECT COALESCE((SELECT to_jsonb(r)::text FROM `+table+` r WHERE id = $1), '')`, id).Scan(&s)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (e *env) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := e.pool.Exec(t.Context(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

func TestArchive_MovesOnlyFinishedReservations(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e := newEnv(t, 5, withClock())
	cancel := func(guest string, r domain.Reservation) {
		t.Helper()
		if _, err := e.svc.Cancel(ctx, guest, r.ID); err != nil {
			t.Fatal(err)
		}
	}

	canceled := e.hold(t, "u_canceled")
	cancel("u_canceled", canceled)
	refunded := e.paid(t, "u_refunded")
	cancel("u_refunded", refunded)
	rejected := e.hold(t, "u_rejected")
	if _, err := e.svc.Pay(ctx, "u_rejected", rejected.ID, e.checkout(t, rejected, "failed")); err != nil {
		t.Fatal(err)
	}
	// An offer: the hold and its waitlist entry point at each other.
	entry := e.waitingEntry(t, "u_offer")
	res, err := e.svc.Hold(ctx, e.offerRequest(entry))
	if err != nil {
		t.Fatal(err)
	}
	offer := res.Reservation
	cancel("u_offer", offer)

	paid := e.paid(t, "u_paid")
	owed := e.paid(t, "u_owed")
	e.pay.FailNext(payment.OpRefund, 1)
	cancel("u_owed", owed)
	unsent := e.hold(t, "u_unsent")
	cancel("u_unsent", unsent)
	e.exec(t, `UPDATE notifications SET status = 'SENT' WHERE reservation_id <> $1`, unsent.ID)

	// One day short of a year after check-out: nothing moves.
	e.clock.Advance(time.Until(e.checkOut.Time()) + DefaultConfig().ArchiveAfter - 24*time.Hour)
	if n, err := e.svc.ArchiveFinished(ctx); err != nil || n != 0 {
		t.Fatalf("before ARCHIVE_AFTER: archived %d, %v; want 0", n, err)
	}

	gone := map[string]uuid.UUID{"canceled": canceled.ID, "refunded": refunded.ID, "rejected": rejected.ID, "offer": offer.ID}
	before := map[string]string{}
	for name, id := range gone {
		before[name] = e.rowJSON(t, "reservations", id)
	}
	e.clock.Advance(3 * 24 * time.Hour)
	if n, err := e.svc.ArchiveFinished(ctx); err != nil || n != len(gone) {
		t.Fatalf("archived %d, %v; want %d", n, err, len(gone))
	}
	for name, id := range gone {
		if _, err := e.pg.Reservation(ctx, id); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("%s is still in reservations (%v)", name, err)
		}
		if got := e.rowJSON(t, "reservations_archive", id); got != before[name] {
			t.Errorf("%s in the archive:\n got %s\nwant %s", name, got, before[name])
		}
		if k := e.kinds(t, id); len(k) != 0 {
			t.Errorf("%s left its messages behind: %v", name, k)
		}
	}
	for name, id := range map[string]uuid.UUID{"paid": paid.ID, "refund owed": owed.ID, "message unsent": unsent.ID} {
		if e.rowJSON(t, "reservations", id) == "" || e.rowJSON(t, "reservations_archive", id) != "" {
			t.Errorf("%s was archived; want it kept", name)
		}
	}
	w, err := e.pg.WaitlistEntry(ctx, entry.ID)
	if err != nil || w.Status != domain.WaitlistCanceled || w.OfferedReservationID != uuid.Nil {
		t.Errorf("the offer's entry = %+v, %v; want CANCELED with no reservation", w, err)
	}
	if n, err := e.svc.ArchiveFinished(ctx); err != nil || n != 0 {
		t.Errorf("second run archived %d, %v; want 0", n, err)
	}
	wantReserved(t, e, 1, 1, 1) // the PAID stay
	e.wantNoViolations(t)
}
