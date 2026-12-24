package booking

import (
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/invariant"
	"github.com/zeayush/hotel-reservation-go/internal/lock"
	"github.com/zeayush/hotel-reservation-go/internal/platform/clock"
	"github.com/zeayush/hotel-reservation-go/internal/store/postgres"
	"github.com/zeayush/hotel-reservation-go/internal/testutil"
	"github.com/zeayush/hotel-reservation-go/internal/testutil/pgtest"
	"github.com/zeayush/hotel-reservation-go/internal/testutil/redistest"
)

func TestMain(m *testing.M) { testutil.Main(m, pgtest.Start, redistest.Start) }

// invariantPath is read from disk, so the tests and the demo judge with one
// query (§4, F26).
const invariantPath = "../../scripts/invariant_check.sql"

// pgStore adapts *postgres.Store to Store, as cmd/api does.
type pgStore struct{ *postgres.Store }

func (s pgStore) WithTx(ctx context.Context, fn func(Tx) error) error {
	return s.Store.WithTx(ctx, func(tx *postgres.Tx) error { return fn(tx) })
}

// hookStore runs afterRead once, after the first ReadSlots: the gap between
// the inventory read and the conditional update, where another writer or an
// expired lock gets in. It is the test hook §12 names; production has none.
// A flag, not a sync.Once: the hook may itself place a hold, whose own
// ReadSlots must not wait for the hook to finish.
type hookStore struct {
	pgStore
	afterRead func()
	fired     atomic.Bool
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
	if err == nil && t.s.afterRead != nil && t.s.fired.CompareAndSwap(false, true) {
		t.s.afterRead()
	}
	return slots, err
}

// lockerKind selects the Locker a test env uses.
type lockerKind int

const (
	memoryLocker    lockerKind = iota // in-process; tests can expire or disable it
	redisLocker                       // real Redis (testcontainers)
	deadRedisLocker                   // nothing listening: every call is ErrUnavailable
)

type envConfig struct {
	nights      int
	overbooking int
	locker      lockerKind
	edits       []func(*Config)
	afterRead   func(*env)
}

type envOption func(*envConfig)

func withConfig(edit func(*Config)) envOption {
	return func(c *envConfig) { c.edits = append(c.edits, edit) }
}

func withAfterRead(fn func(e *env)) envOption {
	return func(c *envConfig) { c.afterRead = fn }
}

func withNights(n int) envOption { return func(c *envConfig) { c.nights = n } }

func withOverbooking(pct int) envOption { return func(c *envConfig) { c.overbooking = pct } }

func withLocker(k lockerKind) envOption { return func(c *envConfig) { c.locker = k } }

type env struct {
	svc      *Service
	pg       *postgres.Store
	pool     *pgxpool.Pool
	locker   *lock.Memory  // nil unless memoryLocker
	rdb      *redis.Client // nil unless redisLocker
	rt       domain.RoomType
	checkIn  domain.Date
	checkOut domain.Date
}

// newEnv creates a hotel in Kolkata with no overbooking (withOverbooking), a
// room type at ₹6,000 a night, and `inventory` rooms on each of 3 nights
// (withNights) starting 30 days from now.
func newEnv(t *testing.T, inventory int, opts ...envOption) *env {
	t.Helper()
	c := envConfig{nights: 3}
	for _, o := range opts {
		o(&c)
	}

	pool := pgtest.New(t)
	pg := postgres.New(pool)
	ctx := t.Context()
	h, err := pg.CreateHotel(ctx, domain.Hotel{
		Name: "Demo Inn", Timezone: "Asia/Kolkata", CheckinTime: domain.TimeOfDay{Hour: 14}, OverbookingPct: c.overbooking,
	})
	if err != nil {
		t.Fatal(err)
	}
	rt, err := pg.CreateRoomType(ctx, domain.RoomType{HotelID: h.ID, Name: "Deluxe", PricePaise: 600_000, RefundPolicy: json.RawMessage(`{"name":"full"}`)})
	if err != nil {
		t.Fatal(err)
	}
	loc, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Fatal(err)
	}
	checkIn := domain.DateOf(time.Now(), loc).AddDays(30)
	if _, err := pg.UpsertSlots(ctx, rt.ID, checkIn, checkIn.AddDays(c.nights-1), inventory); err != nil {
		t.Fatal(err)
	}

	e := &env{pg: pg, pool: pool, rt: rt, checkIn: checkIn, checkOut: checkIn.AddDays(c.nights)}

	var locker lock.Locker
	switch c.locker {
	case redisLocker:
		e.rdb = redistest.New(t)
		locker = lock.NewRedis(e.rdb, clock.Real{})
	case deadRedisLocker:
		dead := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", DialTimeout: 100 * time.Millisecond, MaxRetries: -1})
		t.Cleanup(func() { _ = dead.Close() })
		locker = lock.NewRedis(dead, clock.Real{})
	case memoryLocker:
		e.locker = lock.NewMemory(clock.Real{})
		locker = e.locker
	}

	cfg := DefaultConfig()
	for _, edit := range c.edits {
		edit(&cfg)
	}
	var store Store = pgStore{pg}
	if c.afterRead != nil {
		store = &hookStore{pgStore: pgStore{pg}, afterRead: func() { c.afterRead(e) }}
	}
	e.svc = New(Deps{Store: store, Locker: locker, Config: cfg})
	return e
}

// expireLocks drops every slot lock, as if every TTL had passed at once.
func (e *env) expireLocks(t *testing.T) {
	t.Helper()
	switch {
	case e.locker != nil:
		e.locker.Expire()
	case e.rdb != nil:
		if err := e.rdb.FlushDB(context.Background()).Err(); err != nil {
			t.Error(err)
		}
	}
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

// violations runs scripts/invariant_check.sql against this env's database.
func (e *env) violations(t *testing.T) []invariant.Violation {
	t.Helper()
	view, err := invariant.Load(invariantPath)
	if err != nil {
		t.Fatal(err)
	}
	v, err := invariant.Check(context.Background(), e.pool, view)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func (e *env) wantNoViolations(t *testing.T) {
	t.Helper()
	for _, v := range e.violations(t) {
		t.Errorf("invariant violated: %s", v)
	}
}

func wantReserved(t *testing.T, e *env, want ...int) {
	t.Helper()
	got := e.reserved(t)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("reserved per night = %v, want %v", got, want)
	}
}
