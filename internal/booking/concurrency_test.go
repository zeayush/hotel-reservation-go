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

// The stress tests (§12, F26). Each runs twice: with the lock on real Redis,
// and with Redis down (the optimistic fallback). Goroutines are released by
// one barrier, and every test ends with the invariant check, read from
// scripts/invariant_check.sql.
//
// TODO(Day 5): the book / cancel / expire mix, once cancel and expiry exist.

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
