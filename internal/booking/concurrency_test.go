package booking

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

// The stress tests (§12, F26). Each runs twice: with the lock on real Redis,
// and with Redis down (the optimistic fallback). Goroutines are released by
// one barrier, and every test ends with the invariant check, read from
// scripts/invariant_check.sql.

type setup struct {
	name string
	opts []envOption
}

// contended is the config for many-goroutine tests: waits and retries long
// enough that "exactly N succeed" depends on correctness, not on a timeout.
var contended = withConfig(func(c *Config) {
	c.LockWait = 15 * time.Second
	c.OptimisticMaxRetries = 12
})

var setups = []setup{
	{"lock", []envOption{withLocker(redisLocker), contended}},
	{"redis-down", []envOption{withLocker(deadRedisLocker), contended}},
}

func forEachSetup(t *testing.T, fn func(t *testing.T, s setup)) {
	t.Helper()
	for _, s := range setups {
		t.Run(s.name, func(t *testing.T) {
			t.Parallel()
			fn(t, s)
		})
	}
}

type tally struct {
	ok, soldOut, busy int
	ids               map[uuid.UUID]int // reservation ID → responses carrying it
}

// race starts n holds that block on one barrier, releases them together
// (close(start)), and tallies the outcomes. Any other error fails the test.
func (e *env) race(t *testing.T, n int, req func(i int) HoldRequest) tally {
	t.Helper()
	type result struct {
		res HoldResult
		err error
	}
	results := make([]result, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		r := req(i)
		wg.Go(func() {
			<-start
			results[i].res, results[i].err = e.svc.Hold(t.Context(), r)
		})
	}
	close(start)
	wg.Wait()

	tl := tally{ids: make(map[uuid.UUID]int)}
	for i, r := range results {
		switch {
		case r.err == nil:
			tl.ok++
			tl.ids[r.res.Reservation.ID]++
		case errors.Is(r.err, domain.ErrSoldOut):
			tl.soldOut++
		case errors.Is(r.err, domain.ErrSlotBusy):
			tl.busy++
		default:
			t.Errorf("request %d: %v", i, r.err)
		}
	}
	return tl
}

func distinctGuests(e *env) func(int) HoldRequest {
	return func(i int) HoldRequest {
		return e.request(fmt.Sprintf("u_%d", i), fmt.Sprintf("k_%d", i))
	}
}

// Last room: 200 goroutines, inventory 1, no overbooking → exactly one hold.
func TestConcurrency_LastRoom(t *testing.T) {
	forEachSetup(t, func(t *testing.T, s setup) {
		e := newEnv(t, 1, s.opts...)
		tl := e.race(t, 200, distinctGuests(e))
		if tl.ok != 1 || tl.ok+tl.soldOut+tl.busy != 200 {
			t.Errorf("ok %d, sold out %d, busy %d; want exactly 1 ok", tl.ok, tl.soldOut, tl.busy)
		}
		wantReserved(t, e, 1, 1, 1)
		e.wantNoViolations(t)
	})
}

// N rooms: 500 goroutines, inventory 10, no overbooking → exactly 10 holds.
func TestConcurrency_NRooms(t *testing.T) {
	forEachSetup(t, func(t *testing.T, s setup) {
		e := newEnv(t, 10, s.opts...)
		tl := e.race(t, 500, distinctGuests(e))
		if tl.ok != 10 {
			t.Errorf("ok %d, sold out %d, busy %d; want exactly 10 ok", tl.ok, tl.soldOut, tl.busy)
		}
		wantReserved(t, e, 10, 10, 10)
		e.wantNoViolations(t)
	})
}

// Overbooking (F6): 500 goroutines, inventory 10 at 10% → exactly 11 holds.
func TestConcurrency_Overbooking(t *testing.T) {
	forEachSetup(t, func(t *testing.T, s setup) {
		e := newEnv(t, 10, append([]envOption{withOverbooking(10)}, s.opts...)...)
		tl := e.race(t, 500, distinctGuests(e))
		if tl.ok != 11 {
			t.Errorf("ok %d, sold out %d, busy %d; want exactly 11 ok", tl.ok, tl.soldOut, tl.busy)
		}
		wantReserved(t, e, 11, 11, 11)
		e.wantNoViolations(t)
	})
}

// Overlapping stays: inventory 2 over 7 nights; 300 goroutines book random
// sub-ranges of 1-2 rooms. Whatever wins, no night is over capacity and every
// counter matches its reservations.
func TestConcurrency_OverlappingStays(t *testing.T) {
	forEachSetup(t, func(t *testing.T, s setup) {
		e := newEnv(t, 2, append([]envOption{withNights(7)}, s.opts...)...)
		tl := e.race(t, 300, func(i int) HoldRequest {
			rng := rand.New(rand.NewPCG(uint64(i), 42)) //nolint:gosec // deterministic test data
			from := rng.IntN(7)
			to := from + 1 + rng.IntN(7-from)
			r := e.request(fmt.Sprintf("u_%d", i), fmt.Sprintf("k_%d", i))
			r.CheckIn, r.CheckOut = e.checkIn.AddDays(from), e.checkIn.AddDays(to)
			r.Rooms = 1 + rng.IntN(2)
			return r
		})
		if tl.ok == 0 {
			t.Error("no stay booked at all")
		}
		for i, n := range e.reserved(t) {
			if n > 2 {
				t.Errorf("night %d: %d reserved of 2", i, n)
			}
		}
		e.wantNoViolations(t)
	})
}

// Idempotent retry (N2): 50 concurrent requests with one key and one body →
// one reservation, and all 50 responses carry its ID. Inventory is 1, so a
// duplicate that ran the inventory check would answer SOLD_OUT instead.
func TestConcurrency_IdempotentRetry(t *testing.T) {
	forEachSetup(t, func(t *testing.T, s setup) {
		e := newEnv(t, 1, s.opts...)
		tl := e.race(t, 50, func(int) HoldRequest { return e.request("u_1", "same-key") })
		if tl.ok != 50 || len(tl.ids) != 1 {
			t.Errorf("ok %d with %d distinct IDs (sold out %d, busy %d); want 50 responses, 1 ID",
				tl.ok, len(tl.ids), tl.soldOut, tl.busy)
		}
		if c := e.reservationCount(t); c != 1 {
			t.Errorf("%d reservation rows, want 1", c)
		}
		e.wantNoViolations(t)
	})
}

// mixDuration is how long the book / cancel / expire mix runs (§12: 10s).
const mixDuration = 10 * time.Second

// Book / cancel / expire mix: for 10s, workers hold rooms and then cancel,
// pay, fail to pay, pay and cancel, or walk away, while the expiry job runs
// every 20ms against 1-second holds. Payments race expiries (late payments,
// N4) and cancels race both. Afterwards every counter matches its
// reservations, nothing is over capacity, and every late payment is refunded.
func TestConcurrency_BookCancelExpireMix(t *testing.T) {
	forEachSetup(t, func(t *testing.T, s setup) {
		short := withConfig(func(c *Config) { c.HoldTTL, c.HoldGrace = time.Second, 0 })
		e := newEnv(t, 3, append(append([]envOption{}, s.opts...), short)...)
		ctx := t.Context()
		deadline := time.Now().Add(mixDuration)

		var jobs sync.WaitGroup
		jobs.Go(func() {
			for time.Now().Before(deadline) {
				if _, err := e.svc.ExpireHolds(ctx); err != nil {
					t.Errorf("expire: %v", err)
				}
				time.Sleep(20 * time.Millisecond)
			}
		})

		var mu sync.Mutex
		ops := map[string]int{}
		count := func(op string) { mu.Lock(); ops[op]++; mu.Unlock() }

		var workers sync.WaitGroup
		for w := range 16 {
			workers.Go(func() {
				rng := rand.New(rand.NewPCG(uint64(w), 7)) //nolint:gosec // deterministic test data
				guest := fmt.Sprintf("u_%d", w)
				kept := 0
				for n := 0; time.Now().Before(deadline); n++ {
					res, err := e.svc.Hold(ctx, e.request(guest, fmt.Sprintf("k_%d_%d", w, n)))
					switch {
					case errors.Is(err, domain.ErrSoldOut), errors.Is(err, domain.ErrSlotBusy):
						count("hold refused")
						time.Sleep(time.Duration(rng.IntN(20)) * time.Millisecond)
						continue
					case err != nil:
						t.Errorf("hold: %v", err)
						return
					}
					count("held")
					r := res.Reservation
					// Sometimes wait, so the payment or cancel races the expiry.
					time.Sleep(time.Duration(rng.IntN(1200)) * time.Millisecond)
					// Worker 0 keeps its first two paid bookings, so the end
					// state has PAID rooms; everything else is churn, or the 3
					// rooms would fill for good within the first second.
					op, keep := rng.IntN(4), false
					if w == 0 && op == 1 && kept < 2 {
						keep = true
						kept++
					}
					if err := e.mixStep(ctx, op, keep, guest, r); err != nil {
						t.Errorf("step on %s: %v", r.ID, err)
					}
				}
			})
		}
		workers.Wait()
		jobs.Wait()

		// Let the last holds lapse, then collect them.
		time.Sleep(1100 * time.Millisecond)
		if _, err := e.svc.ExpireHolds(ctx); err != nil {
			t.Fatal(err)
		}
		t.Logf("ops: %v; ended: %v", ops, e.endings(t))
		if ops["held"] == 0 {
			t.Fatal("nothing was held")
		}
		e.wantNoViolations(t)
		var pending, owed int
		if err := e.pool.QueryRow(ctx, `
			SELECT count(*) FILTER (WHERE status = 'PENDING'),
			       count(*) FILTER (WHERE refund_paise > 0 AND refund_id IS NULL)
			  FROM reservations`).Scan(&pending, &owed); err != nil {
			t.Fatal(err)
		}
		if pending != 0 || owed != 0 {
			t.Errorf("%d holds left PENDING past expiry, %d refunds owed; want 0 and 0", pending, owed)
		}
		wantReserved(t, e, e.paidRooms(t)...)
	})
}

// mixStep does one of the mix's follow-ups to a hold: 0 cancel it; 1 pay, then
// cancel unless keep; 2 a failed payment; 3 walk away (the expiry job collects
// it).
func (e *env) mixStep(ctx context.Context, op int, keep bool, guest string, r domain.Reservation) error {
	ignore := func(err error) error {
		if errors.Is(err, domain.ErrConflict) || errors.Is(err, domain.ErrInvalidState) {
			return nil // moved under us too many times, or already ended: both fine here
		}
		return err
	}
	checkout := func(outcome string) (string, error) { return e.pay.Checkout(ctx, r.PaymentOrderID, outcome) }
	if r.PaymentOrderID == "" && (op == 1 || op == 2) {
		return nil // expired before its order was stored: nothing to pay
	}
	switch op {
	case 0: // cancel the hold
		_, err := e.svc.Cancel(ctx, guest, r.ID)
		return ignore(err)
	case 1:
		id, err := checkout("captured")
		if err != nil {
			return err
		}
		if _, err := e.svc.Pay(ctx, guest, r.ID, id); err != nil {
			return ignore(err)
		}
		if keep {
			return nil
		}
		_, err = e.svc.Cancel(ctx, guest, r.ID)
		return ignore(err)
	case 2:
		id, err := checkout("failed")
		if err != nil {
			return err
		}
		_, err = e.svc.Pay(ctx, guest, r.ID, id)
		return ignore(err)
	}
	return nil
}

// endings counts the reservations by status and cancel reason, so the log
// shows which of the mix's paths a run took.
func (e *env) endings(t *testing.T) map[string]int {
	t.Helper()
	rows, err := e.pool.Query(t.Context(),
		`SELECT concat_ws('/', status::text, cancel_reason), count(*) FROM reservations GROUP BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var (
			ending string
			n      int
		)
		if err := rows.Scan(&ending, &n); err != nil {
			t.Fatal(err)
		}
		out[ending] = n
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// paidRooms is what each night should hold once every hold has expired: the
// rooms of the PAID reservations.
func (e *env) paidRooms(t *testing.T) []int {
	t.Helper()
	out := make([]int, e.checkIn.DaysUntil(e.checkOut))
	rows, err := e.pool.Query(t.Context(), `SELECT check_in, check_out, rooms FROM reservations WHERE status = 'PAID'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			checkIn, checkOut time.Time
			rooms             int
		)
		if err := rows.Scan(&checkIn, &checkOut, &rooms); err != nil {
			t.Fatal(err)
		}
		from := e.checkIn.DaysUntil(domain.DateFromTime(checkIn))
		to := e.checkIn.DaysUntil(domain.DateFromTime(checkOut))
		for i := from; i < to; i++ {
			out[i] += rooms
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// Lease lost mid-transaction: A reads the last room, then its lock expires
// (every key dropped, as if the TTL ran out under a slow holder). B takes the
// lock and books the room. A's update carries the versions it read before B
// wrote: the version check matches nothing, and A's retry finds the room gone.
// One room, one reservation. Runs on both lockers that can lose a lease.
func TestConcurrency_LeaseLostMidTransaction(t *testing.T) {
	for _, k := range []struct {
		name   string
		locker lockerKind
	}{{"memory", memoryLocker}, {"redis", redisLocker}} {
		t.Run(k.name, func(t *testing.T) {
			t.Parallel()
			var errB error
			e := newEnv(t, 1, withLocker(k.locker), withAfterRead(func(e *env) {
				e.expireLocks(t)
				// B runs to completion inside A's gap. Its own ReadSlots
				// doesn't re-fire the hook.
				_, errB = e.svc.Hold(t.Context(), e.request("u_b", "k_b"))
			}))

			_, errA := e.svc.Hold(t.Context(), e.request("u_a", "k_a"))
			if errB != nil {
				t.Errorf("B: %v, want a hold: A's lock had expired", errB)
			}
			if !errors.Is(errA, domain.ErrSoldOut) {
				t.Errorf("A: %v, want SOLD_OUT: the version check refused its stale write", errA)
			}
			wantReserved(t, e, 1, 1, 1)
			if c := e.reservationCount(t); c != 1 {
				t.Errorf("%d reservation rows, want 1 (A's insert rolled back)", c)
			}
			e.wantNoViolations(t)
		})
	}
}
