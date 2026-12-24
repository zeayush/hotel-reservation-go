package booking

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/lock"
	"github.com/zeayush/hotel-reservation-go/internal/platform/clock"
	"github.com/zeayush/hotel-reservation-go/internal/store/postgres"
	"github.com/zeayush/hotel-reservation-go/internal/testutil/pgtest"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

// pgStore adapts *postgres.Store to Store, as cmd/api does.
type pgStore struct{ *postgres.Store }

func (s pgStore) WithTx(ctx context.Context, fn func(Tx) error) error {
	return s.Store.WithTx(ctx, func(tx *postgres.Tx) error { return fn(tx) })
}

// hookStore runs afterRead once, after the first ReadSlots: the gap between
// the inventory read and the conditional update, where another writer (A3) or
// a pause (A2) gets in.
type hookStore struct {
	pgStore
	afterRead func()
	once      sync.Once
}

func (s *hookStore) WithTx(ctx context.Context, fn func(Tx) error) error {
	return s.pgStore.WithTx(ctx, func(tx Tx) error { return fn(&hookTx{Tx: tx, s: s}) })
}

type hookTx struct {
	Tx
	s *hookStore
}

func (t *hookTx) ReadSlots(ctx context.Context, rt int64, from, to domain.Date) ([]domain.Slot, error) {
	slots, err := t.Tx.ReadSlots(ctx, rt, from, to)
	if err == nil && t.s.afterRead != nil {
		t.s.once.Do(t.s.afterRead)
	}
	return slots, err
}

type env struct {
	svc      *Service
	pg       *postgres.Store
	pool     *pgxpool.Pool
	locker   *lock.Memory
	reg      *prometheus.Registry
	rt       domain.RoomType
	checkIn  domain.Date
	checkOut domain.Date
}

type envOption func(*Deps, *env)

func withConfig(edit func(*Config)) envOption {
	return func(d *Deps, _ *env) { edit(&d.Config) }
}

func withAfterRead(fn func(e *env)) envOption {
	return func(d *Deps, e *env) {
		d.Store = &hookStore{pgStore: pgStore{e.pg}, afterRead: func() { fn(e) }}
	}
}

// newEnv creates a hotel in Kolkata, a room type at ₹6,000 a night, and
// `inventory` rooms on each of the 3 nights starting 30 days from now.
func newEnv(t *testing.T, inventory int, opts ...envOption) *env {
	t.Helper()
	pool := pgtest.New(t)
	pg := postgres.New(pool)
	ctx := t.Context()
	h, err := pg.CreateHotel(ctx, domain.Hotel{Name: "Demo Inn", Timezone: "Asia/Kolkata", CheckinTime: domain.TimeOfDay{Hour: 14}})
	if err != nil {
		t.Fatal(err)
	}
	rt, err := pg.CreateRoomType(ctx, domain.RoomType{HotelID: h.ID, Name: "Deluxe", PricePaise: 600_000, RefundPolicy: json.RawMessage(`{"name":"full"}`)})
	if err != nil {
		t.Fatal(err)
	}
	loc, _ := time.LoadLocation("Asia/Kolkata")
	checkIn := domain.DateOf(time.Now(), loc).AddDays(30)
	if _, err := pg.UpsertSlots(ctx, rt.ID, checkIn, checkIn.AddDays(2), inventory); err != nil {
		t.Fatal(err)
	}

	reg := prometheus.NewRegistry()
	e := &env{pg: pg, pool: pool, reg: reg, rt: rt, checkIn: checkIn, checkOut: checkIn.AddDays(3)}
	e.locker = lock.NewMemory(clock.Real{}, lock.NewMetrics(reg))
	d := Deps{Store: pgStore{pg}, Locker: e.locker, Config: DefaultConfig(), Metrics: NewMetrics(reg)}
	for _, o := range opts {
		o(&d, e)
	}
	e.svc = New(d)
	return e
}

func (e *env) request(guest, key string) HoldRequest {
	return HoldRequest{
		RoomTypeID: e.rt.ID, CheckIn: e.checkIn, CheckOut: e.checkOut, Rooms: 1,
		GuestID: guest, Guest: domain.Guest{Name: "Guest " + guest}, IdempotencyKey: key,
	}
}

// reserved returns total_reserved per night of the stay.
func (e *env) reserved(t *testing.T) []int {
	t.Helper()
	slots, err := e.pg.SlotsForHotel(context.Background(), e.rt.HotelID, e.checkIn, e.checkOut)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]int, len(slots))
	for i, sl := range slots {
		out[i] = sl.TotalReserved
	}
	return out
}

func (e *env) reservationCount(t *testing.T) int {
	t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(), `SELECT count(*) FROM reservations`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// metric sums a counter family, filtered by one label if label != "".
func (e *env) metric(t *testing.T, name, label, value string) float64 {
	t.Helper()
	fams, err := e.reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var sum float64
	for _, f := range fams {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			if label != "" {
				match := false
				for _, lp := range m.GetLabel() {
					if lp.GetName() == label && lp.GetValue() == value {
						match = true
					}
				}
				if !match {
					continue
				}
			}
			sum += m.GetCounter().GetValue()
		}
	}
	return sum
}

func wantReserved(t *testing.T, e *env, want ...int) {
	t.Helper()
	got := e.reserved(t)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("reserved per night = %v, want %v", got, want)
	}
}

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
