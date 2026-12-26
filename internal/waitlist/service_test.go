package waitlist_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zeayush/hotel-reservation-go/internal/booking"
	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/lock"
	"github.com/zeayush/hotel-reservation-go/internal/notify"
	"github.com/zeayush/hotel-reservation-go/internal/payment"
	"github.com/zeayush/hotel-reservation-go/internal/platform/clock"
	"github.com/zeayush/hotel-reservation-go/internal/refund"
	"github.com/zeayush/hotel-reservation-go/internal/reminders"
	"github.com/zeayush/hotel-reservation-go/internal/store/postgres"
	"github.com/zeayush/hotel-reservation-go/internal/testutil/pgtest"
	"github.com/zeayush/hotel-reservation-go/internal/waitlist"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

// The adapters cmd/api uses.
type bookingStore struct{ *postgres.Store }

func (s bookingStore) WithTx(ctx context.Context, fn func(booking.Tx) error) error {
	return s.Store.WithTx(ctx, func(tx *postgres.Tx) error { return fn(tx) })
}

type waitlistStore struct{ *postgres.Store }

func (s waitlistStore) WithTx(ctx context.Context, fn func(waitlist.Tx) error) error {
	return s.Store.WithTx(ctx, func(tx *postgres.Tx) error { return fn(tx) })
}

const offerTTL = 30 * time.Minute

// env is the whole Day 6 loop on one database: booking releases rooms, the
// waitlist offers them, the reminders job sends what both queued.
type env struct {
	pool     *pgxpool.Pool
	pg       *postgres.Store
	clock    *clock.Manual
	pay      *payment.Fake
	booking  *booking.Service
	wl       *waitlist.Service
	sender   *reminders.Job
	notifier *notify.Recording
	rt       domain.RoomType
	checkIn  domain.Date
	checkOut domain.Date
}

// newEnv has one room type with `inventory` rooms on each of 2 nights, 30
// days out, in Kolkata.
func newEnv(t *testing.T, inventory int) *env {
	t.Helper()
	ctx := t.Context()
	pool := pgtest.New(t)
	pg := postgres.New(pool)
	h, err := pg.CreateHotel(ctx, domain.Hotel{Name: "Demo Inn", Timezone: "Asia/Kolkata", CheckinTime: domain.TimeOfDay{Hour: 14}})
	if err != nil {
		t.Fatal(err)
	}
	rt, err := pg.CreateRoomType(ctx, domain.RoomType{
		HotelID: h.ID, Name: "Deluxe", PricePaise: 600_000, RefundPolicy: json.RawMessage(`{"name":"full"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	loc, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Fatal(err)
	}
	checkIn := domain.DateOf(time.Now(), loc).AddDays(30)
	if _, err := pg.UpsertSlots(ctx, rt.ID, checkIn, checkIn.AddDays(1), inventory); err != nil {
		t.Fatal(err)
	}

	// The database's now() sets hold_expires_at. The manual clock starts there;
	// a test that ends one hold backdates it (lapse) instead of moving the
	// clock, which would end the holds made after it too.
	e := &env{
		pool: pool, pg: pg, clock: clock.NewManual(time.Now()), pay: payment.NewFake(), notifier: notify.NewRecording(),
		rt: rt, checkIn: checkIn, checkOut: checkIn.AddDays(2),
	}
	log := slog.New(slog.DiscardHandler)
	e.booking = booking.New(booking.Deps{
		Store: bookingStore{pg}, Locker: lock.NewMemory(clock.Real{}), Payments: e.pay, Policies: refund.DefaultRegistry(),
		Clock: e.clock, Config: booking.DefaultConfig(), Log: log,
		OnRelease: func(ctx context.Context, r domain.Reservation) { e.wl.AfterRelease(ctx, r) },
	})
	e.wl = waitlist.New(waitlist.Deps{Store: waitlistStore{pg}, Booking: e.booking, Clock: e.clock, OfferTTL: offerTTL, Log: log})
	e.sender = reminders.New(pg, e.notifier, e.clock, log)
	return e
}

func (e *env) paid(t *testing.T, guest string) domain.Reservation {
	t.Helper()
	ctx := t.Context()
	res, err := e.booking.Hold(ctx, booking.HoldRequest{
		RoomTypeID: e.rt.ID, CheckIn: e.checkIn, CheckOut: e.checkOut, Rooms: 1,
		GuestID: guest, Guest: domain.Guest{Name: "Guest " + guest}, IdempotencyKey: "k-" + guest,
	})
	if err != nil {
		t.Fatalf("hold for %s: %v", guest, err)
	}
	payID, err := e.pay.Checkout(ctx, res.Reservation.PaymentOrderID, "captured")
	if err != nil {
		t.Fatal(err)
	}
	p, err := e.booking.Pay(ctx, guest, res.Reservation.ID, payID)
	if err != nil || p.Outcome != booking.PayPaid {
		t.Fatalf("pay for %s: %+v, %v", guest, p, err)
	}
	return p.Reservation
}

func (e *env) join(t *testing.T, guest string) domain.WaitlistEntry {
	t.Helper()
	res, err := e.wl.Join(t.Context(), e.joinRequest(guest))
	if err != nil {
		t.Fatalf("join for %s: %v", guest, err)
	}
	return res.Entry
}

func (e *env) joinRequest(guest string) waitlist.JoinRequest {
	return waitlist.JoinRequest{
		RoomTypeID: e.rt.ID, CheckIn: e.checkIn, CheckOut: e.checkOut, Rooms: 1,
		GuestID: guest, Guest: domain.Guest{Name: "Guest " + guest, Email: guest + "@example.com"},
	}
}

func (e *env) entry(t *testing.T, id uuid.UUID) domain.WaitlistEntry {
	t.Helper()
	w, err := e.pg.WaitlistEntry(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func (e *env) send(t *testing.T) reminders.Result {
	t.Helper()
	res, err := e.sender.Run(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// lapse moves a hold's end past the grace, so the next expiry run collects it.
func (e *env) lapse(t *testing.T, id uuid.UUID) {
	t.Helper()
	past := e.clock.Now().Add(-booking.DefaultConfig().HoldGrace - time.Second)
	if _, err := e.pool.Exec(t.Context(), `UPDATE reservations SET hold_expires_at = $2 WHERE id = $1`, id, past); err != nil {
		t.Fatal(err)
	}
}

// offersTo returns the waitlist_offer messages sent to guest.
func (e *env) offersTo(guest string) []notify.Message {
	var out []notify.Message
	for _, m := range e.notifier.Kind(domain.KindWaitlistOffer) {
		if m.To.UserID == guest {
			out = append(out, m)
		}
	}
	return out
}

// The chain of §6.6: A has the last room, B and C wait; A cancels and B is
// offered it; B doesn't pay, the offer lapses, and C is offered it. Each
// offer is sent exactly once.
func TestWaitlist_Chain(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e := newEnv(t, 1)
	a := e.paid(t, "u_a")
	b := e.join(t, "u_b")
	e.clock.Advance(time.Millisecond)
	c := e.join(t, "u_c")

	if _, err := e.booking.Cancel(ctx, "u_a", a.ID); err != nil {
		t.Fatal(err)
	}
	bw := e.entry(t, b.ID)
	if bw.Status != domain.WaitlistOffered || bw.OfferedReservationID == uuid.Nil {
		t.Fatalf("B after A cancels = %+v, want OFFERED", bw)
	}
	if cw := e.entry(t, c.ID); cw.Status != domain.WaitlistWaiting {
		t.Fatalf("C after A cancels = %s, want WAITING (first-fit: no room left)", cw.Status)
	}
	bHold, err := e.pg.Reservation(ctx, bw.OfferedReservationID)
	if err != nil {
		t.Fatal(err)
	}
	if bHold.Source != domain.SourceWaitlist || bHold.Status != domain.StatusPending ||
		bHold.HoldExpiresAt.Sub(bHold.CreatedAt) < offerTTL-time.Minute {
		t.Errorf("B's hold = %+v, want a PENDING waitlist hold of WAITLIST_OFFER_TTL", bHold)
	}
	e.send(t)
	if got := e.offersTo("u_b"); len(got) != 1 || got[0].Data["offer_link"] == nil {
		t.Fatalf("offers to B = %+v, want one with offer_link", got)
	}

	// B never pays: past the offer and the grace, the expiry job ends it.
	e.lapse(t, bHold.ID)
	if n, err := e.booking.ExpireHolds(ctx); err != nil || n != 1 {
		t.Fatalf("expire = %d, %v; want B's hold", n, err)
	}
	if s := e.entry(t, b.ID).Status; s != domain.WaitlistExpired {
		t.Errorf("B after the lapse = %s, want EXPIRED", s)
	}
	cw := e.entry(t, c.ID)
	if cw.Status != domain.WaitlistOffered {
		t.Fatalf("C after B lapses = %s, want OFFERED", cw.Status)
	}

	// The promoter running again, as the job does, offers nothing new.
	if n, err := e.wl.PromoteAll(ctx); err != nil || n != 0 {
		t.Errorf("job pass = %d, %v; want 0", n, err)
	}
	e.send(t)
	e.send(t)
	if got := e.offersTo("u_b"); len(got) != 1 {
		t.Errorf("B got %d offers, want exactly 1", len(got))
	}
	if got := e.offersTo("u_c"); len(got) != 1 {
		t.Errorf("C got %d offers, want exactly 1", len(got))
	}
	if n := len(e.notifier.Kind(domain.KindWaitlistJoined)); n != 2 {
		t.Errorf("%d waitlist_joined sent, want 2", n)
	}

	// C pays: the entry is FULFILLED.
	cHold, err := e.pg.Reservation(ctx, cw.OfferedReservationID)
	if err != nil {
		t.Fatal(err)
	}
	payID, err := e.pay.Checkout(ctx, cHold.PaymentOrderID, "captured")
	if err != nil {
		t.Fatal(err)
	}
	if p, err := e.booking.Pay(ctx, "u_c", cHold.ID, payID); err != nil || p.Outcome != booking.PayPaid {
		t.Fatalf("C pays = %+v, %v", p, err)
	}
	if s := e.entry(t, c.ID).Status; s != domain.WaitlistFulfilled {
		t.Errorf("C after paying = %s, want FULFILLED", s)
	}
}

func TestJoin_OnlyWhenSoldOutAndOncePerStay(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e := newEnv(t, 1)

	if _, err := e.wl.Join(ctx, e.joinRequest("u_b")); !errors.Is(err, domain.ErrAvailableBookDirectly) {
		t.Errorf("join with a free room = %v, want ErrAvailableBookDirectly", err)
	}
	e.paid(t, "u_a")
	first, err := e.wl.Join(ctx, e.joinRequest("u_b"))
	if err != nil || first.Existing {
		t.Fatalf("join = %+v, %v", first, err)
	}
	again, err := e.wl.Join(ctx, e.joinRequest("u_b"))
	if err != nil || !again.Existing || again.Entry.ID != first.Entry.ID {
		t.Errorf("join again = %+v, %v; want the live entry", again, err)
	}

	noSlot := e.joinRequest("u_c")
	noSlot.CheckOut = e.checkOut.AddDays(1)
	if _, err := e.wl.Join(ctx, noSlot); !errors.Is(err, domain.ErrNotBookable) {
		t.Errorf("join for a night with no slot = %v, want ErrNotBookable", err)
	}
	bad := e.joinRequest("u_c")
	bad.Guest.Name = ""
	var ve *domain.ValidationError
	if _, err := e.wl.Join(ctx, bad); !errors.As(err, &ve) {
		t.Errorf("join without a name = %v, want a validation error", err)
	}

	if _, err := e.wl.Get(ctx, "u_x", first.Entry.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("another guest's entry = %v, want ErrNotFound", err)
	}
}

// Leaving with an offer cancels its hold, and the room goes to the next guest.
func TestLeave_OfferedCancelsTheHoldAndPromotesTheNext(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e := newEnv(t, 1)
	a := e.paid(t, "u_a")
	b := e.join(t, "u_b")
	e.clock.Advance(time.Millisecond)
	c := e.join(t, "u_c")
	if _, err := e.booking.Cancel(ctx, "u_a", a.ID); err != nil {
		t.Fatal(err)
	}
	offered := e.entry(t, b.ID)

	left, err := e.wl.Leave(ctx, "u_b", b.ID)
	if err != nil || left.Status != domain.WaitlistCanceled {
		t.Fatalf("leave = %+v, %v; want CANCELED", left, err)
	}
	if r, _ := e.pg.Reservation(ctx, offered.OfferedReservationID); r.Status != domain.StatusCanceled {
		t.Errorf("B's hold after leaving = %s, want CANCELED", r.Status)
	}
	if s := e.entry(t, c.ID).Status; s != domain.WaitlistOffered {
		t.Errorf("C = %s, want OFFERED", s)
	}
	if again, err := e.wl.Leave(ctx, "u_b", b.ID); err != nil || again.Status != domain.WaitlistCanceled {
		t.Errorf("leave again = %+v, %v", again, err)
	}
	if left, err := e.wl.Leave(ctx, "u_c", c.ID); err != nil || left.Status != domain.WaitlistCanceled {
		t.Errorf("C leaves = %+v, %v", left, err)
	}
}

// An entry whose check-in has passed is expired by the promoter, not offered.
func TestPromote_ExpiresEntriesPastCheckIn(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e := newEnv(t, 1)
	a := e.paid(t, "u_a")
	b := e.join(t, "u_b")
	e.clock.Advance(31 * 24 * time.Hour)
	if _, err := e.wl.Promote(ctx, e.rt.ID, a.CheckIn, a.CheckOut); err != nil {
		t.Fatal(err)
	}
	if s := e.entry(t, b.ID).Status; s != domain.WaitlistExpired {
		t.Errorf("B = %s, want EXPIRED", s)
	}
}
