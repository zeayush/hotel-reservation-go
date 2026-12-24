package booking

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

// Hold tests on the memory locker and real Postgres. The env helpers are in
// env_test.go; the many-goroutine tests in concurrency_test.go.

func TestHold_CreatesHoldAndReplays(t *testing.T) {
	t.Parallel()
	e := newEnv(t, 2)
	ctx := t.Context()

	res, err := e.svc.Hold(ctx, e.request("u_1", "k1"))
	if err != nil {
		t.Fatal(err)
	}
	r := res.Reservation
	if res.Replayed || r.Status != domain.StatusPendingPayment || r.AmountPaise != 3*600_000 || r.Currency != "INR" {
		t.Errorf("hold = %+v", res)
	}
	if d := time.Until(r.HoldExpiresAt); d < 9*time.Minute || d > 11*time.Minute {
		t.Errorf("hold expires in %v, want about 10m", d)
	}
	wantReserved(t, e, 1, 1, 1)

	again, err := e.svc.Hold(ctx, e.request("u_1", "k1"))
	if err != nil || !again.Replayed || again.Reservation.ID != r.ID {
		t.Errorf("same key again = %+v, %v; want a replay of %s", again, err, r.ID)
	}
	wantReserved(t, e, 1, 1, 1)

	// The key is scoped to the guest: another guest with the same key books.
	other, err := e.svc.Hold(ctx, e.request("u_2", "k1"))
	if err != nil || other.Replayed || other.Reservation.ID == r.ID {
		t.Errorf("another guest, same key = %+v, %v", other, err)
	}
	wantReserved(t, e, 2, 2, 2)

	got, err := e.svc.Get(ctx, "u_1", r.ID)
	if err != nil || got.ID != r.ID {
		t.Errorf("Get = %+v, %v", got, err)
	}
	if _, err := e.svc.Get(ctx, "u_2", r.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("Get by another guest = %v, want ErrNotFound", err)
	}
}

// A1: inventory 1; two requests with one key start together. Both must get
// the same reservation: one created, one replayed. Before A1 the duplicate
// read reserved = 1 and answered SOLD_OUT for the guest's own room.
func TestHold_DuplicateKeyWaitsForOriginal(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"lock", "optimistic"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, 1)
			if path == "optimistic" {
				// Both go straight to the database; the unique index does the
				// waiting.
				e.locker.SetUnavailable(true)
			}
			const n = 10
			results := make([]HoldResult, n)
			errs := make([]error, n)
			start := make(chan struct{})
			var wg sync.WaitGroup
			for i := range n {
				wg.Go(func() {
					<-start
					results[i], errs[i] = e.svc.Hold(t.Context(), e.request("u_1", "same-key"))
				})
			}
			close(start)
			wg.Wait()

			created := 0
			for i := range n {
				if errs[i] != nil {
					t.Fatalf("request %d: %v", i, errs[i])
				}
				if results[i].Reservation.ID != results[0].Reservation.ID {
					t.Errorf("request %d got %s, request 0 got %s", i, results[i].Reservation.ID, results[0].Reservation.ID)
				}
				if !results[i].Replayed {
					created++
				}
			}
			if created != 1 {
				t.Errorf("%d created, want 1 (the rest replays)", created)
			}
			wantReserved(t, e, 1, 1, 1)
			if c := e.reservationCount(t); c != 1 {
				t.Errorf("%d reservation rows, want 1", c)
			}
		})
	}
}

func TestHold_IdempotencyMismatch(t *testing.T) {
	t.Parallel()
	e := newEnv(t, 5)
	ctx := t.Context()
	if _, err := e.svc.Hold(ctx, e.request("u_1", "k")); err != nil {
		t.Fatal(err)
	}
	two := e.request("u_1", "k")
	two.Rooms = 2
	if _, err := e.svc.Hold(ctx, two); !errors.Is(err, domain.ErrIdempotencyMismatch) {
		t.Errorf("same key, different body: %v, want ErrIdempotencyMismatch", err)
	}

	// Concurrently: one wins, the other is a mismatch, never a second hold.
	a, b := e.request("u_2", "k2"), e.request("u_2", "k2")
	b.Rooms = 2
	var errA, errB error
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() { <-start; _, errA = e.svc.Hold(ctx, a) })
	wg.Go(func() { <-start; _, errB = e.svc.Hold(ctx, b) })
	close(start)
	wg.Wait()
	mismatches := 0
	for _, err := range []error{errA, errB} {
		switch {
		case errors.Is(err, domain.ErrIdempotencyMismatch):
			mismatches++
		case err != nil:
			t.Errorf("unexpected error: %v", err)
		}
	}
	if mismatches != 1 {
		t.Errorf("concurrent different bodies: %d mismatches (A: %v, B: %v), want 1", mismatches, errA, errB)
	}
}

func TestHold_SoldOutAndNotBookable(t *testing.T) {
	t.Parallel()
	e := newEnv(t, 1)
	ctx := t.Context()

	// The middle night has no room left: SOLD_OUT, and nothing reserved on the
	// other two.
	if _, err := e.pg.PatchSlot(ctx, e.rt.ID, e.checkIn.AddDays(1), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Hold(ctx, e.request("u_1", "k1")); !errors.Is(err, domain.ErrSoldOut) {
		t.Errorf("partial availability: %v, want ErrSoldOut", err)
	}
	wantReserved(t, e, 0, 0, 0)

	// A night with no slot: NOT_BOOKABLE.
	long := e.request("u_1", "k2")
	long.CheckOut = e.checkOut.AddDays(1)
	if _, err := e.svc.Hold(ctx, long); !errors.Is(err, domain.ErrNotBookable) {
		t.Errorf("missing night: %v, want ErrNotBookable", err)
	}
	if c := e.reservationCount(t); c != 0 {
		t.Errorf("%d reservation rows after failed holds, want 0 (the insert rolls back)", c)
	}
	if got := e.metric(t, "booking_holds_total", "outcome", outcomeSoldOut); got != 1 {
		t.Errorf("holds_total{sold_out} = %v", got)
	}
}

func TestHold_LastRoom(t *testing.T) {
	t.Parallel()
	e := newEnv(t, 1)
	const n = 20
	var ok, soldOut, busy atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			<-start
			_, err := e.svc.Hold(t.Context(), e.request(fmt.Sprintf("u_%d", i), "k"))
			switch {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, domain.ErrSoldOut):
				soldOut.Add(1)
			case errors.Is(err, domain.ErrSlotBusy):
				busy.Add(1)
			default:
				t.Errorf("guest %d: %v", i, err)
			}
		})
	}
	close(start)
	wg.Wait()
	if ok.Load() != 1 || ok.Load()+soldOut.Load()+busy.Load() != n {
		t.Errorf("ok %d, sold out %d, busy %d; want exactly 1 ok", ok.Load(), soldOut.Load(), busy.Load())
	}
	wantReserved(t, e, 1, 1, 1)
}

// A3: another writer bumps a version between our read and our update while
// our lease is still held. That is a version conflict, not a lost lock.
func TestHold_VersionConflictWithLeaseHeld(t *testing.T) {
	t.Parallel()
	e := newEnv(t, 2, withAfterRead(func(e *env) {
		// An admin PATCH, say: it doesn't take the slot locks.
		if _, err := e.pool.Exec(context.Background(),
			`UPDATE room_inventory SET version = version + 1 WHERE room_type_id = $1 AND stay_date = $2`,
			e.rt.ID, e.checkIn.AddDays(1).Time()); err != nil {
			panic(err)
		}
	}))
	res, err := e.svc.Hold(t.Context(), e.request("u_1", "k"))
	if err != nil || res.Replayed {
		t.Fatalf("hold = %+v, %v; want it to succeed on the optimistic retry", res, err)
	}
	wantReserved(t, e, 1, 1, 1)
	if got := e.metric(t, "version_conflicts_total", "path", pathLock); got != 1 {
		t.Errorf("version_conflicts_total{path=lock} = %v, want 1", got)
	}
	if got := e.metric(t, "lock_lost_total", "", ""); got != 0 {
		t.Errorf("lock_lost_total = %v, want 0: the lease was held throughout", got)
	}
}

// A3, the other branch: the lease was lost mid-transaction and another holder
// wrote. lock_lost_total counts it, once.
func TestHold_VersionConflictAfterLeaseLost(t *testing.T) {
	t.Parallel()
	e := newEnv(t, 2, withAfterRead(func(e *env) {
		e.locker.Expire() // every TTL passes at once
		if _, err := e.pool.Exec(context.Background(),
			`UPDATE room_inventory SET version = version + 1 WHERE room_type_id = $1`, e.rt.ID); err != nil {
			panic(err)
		}
	}))
	if _, err := e.svc.Hold(t.Context(), e.request("u_1", "k")); err != nil {
		t.Fatalf("hold: %v; want it to succeed on the optimistic retry", err)
	}
	if got := e.metric(t, "lock_lost_total", "", ""); got != 1 {
		t.Errorf("lock_lost_total = %v, want 1 (Held and Release both saw it)", got)
	}
	if got := e.metric(t, "version_conflicts_total", "path", pathLock); got != 0 {
		t.Errorf("version_conflicts_total{path=lock} = %v, want 0", got)
	}
}

func TestHold_FallsBackWhenLockUnavailable(t *testing.T) {
	t.Parallel()
	e := newEnv(t, 1)
	e.locker.SetUnavailable(true)
	if _, err := e.svc.Hold(t.Context(), e.request("u_1", "k")); err != nil {
		t.Fatal(err)
	}
	wantReserved(t, e, 1, 1, 1)
	if got := e.metric(t, "booking_fallback_total", "", ""); got != 1 {
		t.Errorf("booking_fallback_total = %v, want 1", got)
	}
}

// A2, guard on: a holder that stalls between read and write past its lease
// deadline minus 1s fails on its next statement and writes nothing.
func TestHold_TxGuardStopsStaleHolder(t *testing.T) {
	t.Parallel()
	e := newEnv(t, 1,
		withConfig(func(c *Config) { c.LockTTL = 1200 * time.Millisecond }), // guard deadline: +200ms
		withAfterRead(func(*env) { time.Sleep(400 * time.Millisecond) }),   // a "GC pause": ignores ctx
	)
	_, err := e.svc.Hold(t.Context(), e.request("u_1", "k"))
	if !errors.Is(err, domain.ErrSlotBusy) {
		t.Fatalf("stale holder: %v, want ErrSlotBusy from the guard", err)
	}
	wantReserved(t, e, 0, 0, 0)
	if c := e.reservationCount(t); c != 0 {
		t.Errorf("%d reservation rows, want 0", c)
	}
	if got := e.metric(t, "lock_tx_deadline_total", "", ""); got != 1 {
		t.Errorf("lock_tx_deadline_total = %v, want 1", got)
	}
}

func TestHold_WaitlistHoldRefusedUntilMarkOffered(t *testing.T) {
	t.Parallel()
	e := newEnv(t, 1)
	r := e.request("u_1", "")
	r.Source = domain.SourceWaitlist
	r.WaitlistEntryID = e.svc.ids.New()
	r.IdempotencyKey = WaitlistKey(r.WaitlistEntryID)
	if _, err := e.svc.Hold(t.Context(), r); err == nil {
		t.Error("waitlist hold accepted before MarkOffered exists (A9)")
	}
	if c := e.reservationCount(t); c != 0 {
		t.Errorf("%d reservation rows, want 0", c)
	}
}
