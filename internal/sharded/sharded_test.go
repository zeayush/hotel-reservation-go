package sharded

import (
	"encoding/json"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zeayush/hotel-reservation-go/internal/booking"
	"github.com/zeayush/hotel-reservation-go/internal/catalog"
	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/invariant"
	"github.com/zeayush/hotel-reservation-go/internal/lock"
	"github.com/zeayush/hotel-reservation-go/internal/notify"
	"github.com/zeayush/hotel-reservation-go/internal/payment"
	"github.com/zeayush/hotel-reservation-go/internal/platform/clock"
	"github.com/zeayush/hotel-reservation-go/internal/platform/ids"
	"github.com/zeayush/hotel-reservation-go/internal/refund"
	"github.com/zeayush/hotel-reservation-go/internal/store/postgres"
	"github.com/zeayush/hotel-reservation-go/internal/testutil/pgtest"
	"github.com/zeayush/hotel-reservation-go/internal/waitlist"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

const invariantPath = "../../scripts/invariant_check.sql"

type env struct {
	set   *Set
	pools []*pgxpool.Pool
	pay   *payment.Fake
}

// newEnv builds n shards on n fresh databases, each set up by InitShard as
// `api shards init` does.
func newEnv(t *testing.T, n int) *env {
	t.Helper()
	e := &env{pay: payment.NewFake()}
	common := Common{
		Clock: clock.Real{}, IDs: ids.V7{}, Locker: lock.NewMemory(clock.Real{}), Payments: e.pay,
		Policies: refund.DefaultRegistry(), Notifier: notify.NewRecording(), Booking: booking.DefaultConfig(),
		OfferTTL: 30 * time.Minute, WindowDays: 730, Log: slog.New(slog.DiscardHandler),
	}
	shards := make([]*Shard, n)
	for k := range n {
		pool := pgtest.New(t)
		store := postgres.New(pool)
		if err := store.InitShard(t.Context(), k, n); err != nil {
			t.Fatal(err)
		}
		if err := store.CheckShard(t.Context(), k, n); err != nil {
			t.Fatal(err)
		}
		e.pools = append(e.pools, pool)
		shards[k] = NewShard(k, n, store, common)
	}
	e.set = New(shards)
	return e
}

type hotel struct {
	h        domain.Hotel
	rt       domain.RoomType
	checkIn  domain.Date
	checkOut domain.Date
}

// hotel creates a hotel with one room type and `rooms` rooms for 2 nights,
// 30 days out, all through the Set.
func (e *env) hotel(t *testing.T, name string, rooms int) hotel {
	t.Helper()
	ctx := t.Context()
	pct := 0
	h, err := e.set.Catalog.CreateHotel(ctx, catalog.HotelInput{Name: name, Timezone: "Asia/Kolkata", OverbookingPct: &pct})
	if err != nil {
		t.Fatal(err)
	}
	rt, err := e.set.Catalog.CreateRoomType(ctx, h.ID, catalog.RoomTypeInput{
		Name: "Deluxe", PricePaise: 600_000, RefundPolicy: json.RawMessage(`{"name":"full"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	loc, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Fatal(err)
	}
	in := domain.DateOf(time.Now(), loc).AddDays(30)
	if _, err := e.set.Inventory.CreateSlots(ctx, rt.ID, in, in.AddDays(1), rooms); err != nil {
		t.Fatal(err)
	}
	return hotel{h: h, rt: rt, checkIn: in, checkOut: in.AddDays(2)}
}

func (e *env) hold(t *testing.T, x hotel, guest, key string) domain.Reservation {
	t.Helper()
	res, err := e.set.Booking.Hold(t.Context(), booking.HoldRequest{
		RoomTypeID: x.rt.ID, CheckIn: x.checkIn, CheckOut: x.checkOut, Rooms: 1,
		GuestID: guest, Guest: domain.Guest{Name: "Guest " + guest}, IdempotencyKey: key,
	})
	if err != nil {
		t.Fatalf("hold %s at hotel %d: %v", key, x.h.ID, err)
	}
	return res.Reservation
}

func (e *env) wantNoViolations(t *testing.T) {
	t.Helper()
	view, err := invariant.Load(invariantPath)
	if err != nil {
		t.Fatal(err)
	}
	for k, pool := range e.pools {
		v, err := invariant.Check(t.Context(), pool, view)
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range v {
			t.Errorf("shard %d: invariant violated: %s", k, x)
		}
	}
}

func count(t *testing.T, pool *pgxpool.Pool, table string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM "+table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// §9's sharding test, N = 2: hotels spread over the shards, everything about
// a hotel lands on its shard, IDs route back, and the guest's list merges.
func TestSharding_TwoShards(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e := newEnv(t, 2)

	a := e.hotel(t, "Alpha", 1) // both shards empty: shard 0
	b := e.hotel(t, "Beta", 1)  // shard 0 has one: shard 1
	if a.h.ID%2 != 0 || a.rt.ID%2 != 0 || b.h.ID%2 != 1 || b.rt.ID%2 != 1 {
		t.Fatalf("ids: alpha %d/%d, beta %d/%d; want alpha even (shard 0), beta odd (shard 1)", a.h.ID, a.rt.ID, b.h.ID, b.rt.ID)
	}
	for k, pool := range e.pools {
		if n := count(t, pool, "hotels"); n != 1 {
			t.Errorf("shard %d has %d hotels, want 1", k, n)
		}
	}
	hotels, err := e.set.Catalog.Hotels(ctx)
	if err != nil || len(hotels) != 2 || hotels[0].ID > hotels[1].ID {
		t.Errorf("hotels = %+v, %v; want both, by id", hotels, err)
	}

	ra := e.hold(t, a, "u_1", "k-a")
	time.Sleep(5 * time.Millisecond) // created_at orders the merged list
	rb := e.hold(t, b, "u_1", "k-b")
	if ids.ShardOf(ra.ID, 2) != 0 || ids.ShardOf(rb.ID, 2) != 1 {
		t.Errorf("reservation shards: %d, %d; want 0, 1", ids.ShardOf(ra.ID, 2), ids.ShardOf(rb.ID, 2))
	}
	if count(t, e.pools[0], "reservations") != 1 || count(t, e.pools[1], "reservations") != 1 {
		t.Error("each reservation must live on its hotel's shard")
	}

	got, err := e.set.Booking.Get(ctx, "u_1", rb.ID)
	if err != nil || got.HotelID != b.h.ID {
		t.Errorf("get = %+v, %v", got, err)
	}
	list, err := e.set.Booking.List(ctx, "u_1")
	if err != nil || len(list) != 2 || list[0].ID != rb.ID || list[1].ID != ra.ID {
		t.Errorf("list = %v, %v; want beta's then alpha's (newest first)", resIDs(list), err)
	}

	// The last room at Alpha is held: SOLD_OUT routes to shard 0, and the
	// waitlist entry lives there too.
	if _, err := e.set.Booking.Hold(ctx, booking.HoldRequest{
		RoomTypeID: a.rt.ID, CheckIn: a.checkIn, CheckOut: a.checkOut, Rooms: 1,
		GuestID: "u_2", Guest: domain.Guest{Name: "Two"}, IdempotencyKey: "k-a2",
	}); !errors.Is(err, domain.ErrSoldOut) {
		t.Errorf("second hold at alpha = %v, want SOLD_OUT", err)
	}
	joined, err := e.set.Waitlist.Join(ctx, waitlist.JoinRequest{
		RoomTypeID: a.rt.ID, CheckIn: a.checkIn, CheckOut: a.checkOut, Rooms: 1, GuestID: "u_2", Guest: domain.Guest{Name: "Two"},
	})
	if err != nil || ids.ShardOf(joined.Entry.ID, 2) != 0 {
		t.Fatalf("join = %+v, %v; want an entry on shard 0", joined, err)
	}

	// Cancel routes by UUID; the release promotes shard 0's waitlist.
	if _, err := e.set.Booking.Cancel(ctx, "u_1", ra.ID); err != nil {
		t.Fatal(err)
	}
	entry, err := e.set.Waitlist.Get(ctx, "u_2", joined.Entry.ID)
	if err != nil || entry.Status != domain.WaitlistOffered {
		t.Errorf("entry after cancel = %+v, %v; want OFFERED", entry, err)
	}

	avail, err := e.set.Inventory.Availability(ctx, b.h.ID, b.checkIn, b.checkOut, 1)
	if err != nil || len(avail.RoomTypes) != 1 || avail.RoomTypes[0].Available != 0 {
		t.Errorf("beta's availability = %+v, %v; want its one room held", avail, err)
	}
	e.wantNoViolations(t)
}

// N = 1 is a single database: nothing is stamped or split.
func TestSharding_OneShard(t *testing.T) {
	t.Parallel()
	e := newEnv(t, 1)
	a := e.hotel(t, "Alpha", 2)
	b := e.hotel(t, "Beta", 2)
	if b.h.ID != a.h.ID+1 {
		t.Errorf("ids %d, %d; want consecutive", a.h.ID, b.h.ID)
	}
	e.hold(t, a, "u_1", "k-a")
	e.hold(t, b, "u_1", "k-b")
	if list, err := e.set.Booking.List(t.Context(), "u_1"); err != nil || len(list) != 2 {
		t.Errorf("list = %d, %v", len(list), err)
	}
	e.wantNoViolations(t)
}

func TestMergeNewestFirst(t *testing.T) {
	t.Parallel()
	at := func(m int) domain.Reservation {
		return domain.Reservation{ID: uuid.New(), CreatedAt: time.Date(2026, 12, 24, 10, m, 0, 0, time.UTC)}
	}
	r1, r2, r3, r4 := at(1), at(2), at(3), at(4)
	got := mergeNewestFirst([][]domain.Reservation{{r3, r1}, {r4, r2}}, 3)
	if len(got) != 3 || got[0].ID != r4.ID || got[1].ID != r3.ID || got[2].ID != r2.ID {
		t.Errorf("merged = %v", resIDs(got))
	}
}

func resIDs(rs []domain.Reservation) []string {
	out := make([]string, len(rs))
	for i, r := range rs {
		out[i] = r.ID.String()[:8] + "…" + r.ID.String()[34:]
	}
	return out
}
