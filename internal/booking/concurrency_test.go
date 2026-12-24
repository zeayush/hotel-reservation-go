package booking

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

// The concurrency tests (PLAN.md §13, plus A1 and A2). Each correctness test
// runs against three setups, and every test ends with the invariant check,
// read from scripts/invariant_check.sql. "Naive is broken" proves the check
// can fail at all.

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
	{"optimistic", []envOption{withConfig(func(c *Config) { c.Strategy = StrategyOptimistic }), contended}},
	{"lock-redis-down", []envOption{withLocker(deadRedisLocker), contended}},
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

// Last room: 200 goroutines, inventory 1 → exactly one hold.
func TestConcurrency_LastRoom(t *testing.T) {
	forEachSetup(t, func(t *testing.T, s setup) {
		e := newEnv(t, 1, s.opts...)
		tl := e.race(t, 200, distinctGuests(e))
		if tl.ok != 1 || tl.ok+tl.soldOut+tl.busy != 200 {
			t.Errorf("ok %d, sold out %d, busy %d; want exactly 1 ok", tl.ok, tl.soldOut, tl.busy)
		}
		wantReserved(t, e, 1, 1, 1)
		e.wantNoViolations(t)
		if s.name == "lock-redis-down" {
			if got := e.metric(t, "booking_fallback_total", "", ""); got == 0 {
				t.Error("booking_fallback_total = 0 with Redis down")
			}
		}
	})
}

// N rooms: 500 goroutines, inventory 10 → exactly 10 holds.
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

// Idempotent retry (A1): 50 concurrent requests with one key and one body →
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

// Naive is broken: if this test passes, the invariant check can catch a
// double booking, so the other tests' clean checks mean something.
func TestConcurrency_NaiveIsBroken(t *testing.T) {
	t.Parallel()
	e := newEnv(t, 1, withConfig(func(c *Config) { c.Strategy = StrategyNaive }))
	tl := e.race(t, 50, distinctGuests(e))
	if tl.ok <= 1 {
		t.Errorf("naive: %d holds for 1 room; the race didn't happen", tl.ok)
	}
	v := e.violations(t)
	if len(v) == 0 {
		t.Fatal("naive strategy: the invariant check found nothing; it can't be trusted")
	}
	t.Logf("naive: %d holds for 1 room; %d violations, e.g. %s", tl.ok, len(v), v[0])
}

// Stale holder (A2): lock TTL 2s; A pauses 2.5s between read and update; B
// starts at 2.1s, after A's lease expired. Run with the guard on and off: two
// layers, each stopping the stale write in its own way.
func TestConcurrency_StaleHolder(t *testing.T) {
	for _, guard := range []bool{true, false} {
		t.Run(fmt.Sprintf("guard=%v", guard), func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, 1, withLocker(redisLocker), withConfig(func(c *Config) {
				c.LockTTL = 2 * time.Second
				c.LockTxGuard = guard
				c.Chaos = true
			}))

			var errA, errB error
			var wg sync.WaitGroup
			wg.Go(func() {
				ctx := WithChaosPause(t.Context(), 2500*time.Millisecond)
				_, errA = e.svc.Hold(ctx, e.request("u_a", "k_a"))
			})
			wg.Go(func() {
				time.Sleep(2100 * time.Millisecond)
				_, errB = e.svc.Hold(t.Context(), e.request("u_b", "k_b"))
			})
			wg.Wait()

			if errB != nil {
				t.Errorf("B: %v, want a hold: A's lease had expired", errB)
			}
			if guard {
				// The guard's deadline (TTL - 1s) passed during the pause: A's
				// next statement failed and nothing was written.
				if !errors.Is(errA, domain.ErrSlotBusy) {
					t.Errorf("A: %v, want SLOT_BUSY from the transaction guard", errA)
				}
				if got := e.metric(t, "lock_tx_deadline_total", "", ""); got != 1 {
					t.Errorf("lock_tx_deadline_total = %v, want 1", got)
				}
			} else {
				// No guard: A's update ran with pre-pause versions, matched 0
				// rows (layer 2), Held said the lease was gone (A3), and the
				// optimistic retry saw B's room.
				if !errors.Is(errA, domain.ErrSoldOut) {
					t.Errorf("A: %v, want SOLD_OUT via the version check", errA)
				}
				if got := e.metric(t, "lock_lost_total", "", ""); got != 1 {
					t.Errorf("lock_lost_total = %v, want 1", got)
				}
			}
			if got := e.metric(t, "chaos_pauses_total", "", ""); got != 1 {
				t.Errorf("chaos_pauses_total = %v, want 1 (the retry must not pause again)", got)
			}
			wantReserved(t, e, 1, 1, 1)
			e.wantNoViolations(t)
		})
	}
}
