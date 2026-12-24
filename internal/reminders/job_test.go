package reminders

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/notify"
	"github.com/zeayush/hotel-reservation-go/internal/platform/clock"
)

var t0 = time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

// fakeStore keeps notifications in memory and claims like the SQL does: due
// PENDING rows, attempts bumped.
type fakeStore struct {
	mu           sync.Mutex
	rows         map[uuid.UUID]*row
	reservations map[uuid.UUID]domain.Reservation
}

type row struct {
	n          domain.Notification
	externalID string
	reason     string
	nextAt     time.Time
}

func newFakeStore() *fakeStore {
	return &fakeStore{rows: map[uuid.UUID]*row{}, reservations: map[uuid.UUID]domain.Reservation{}}
}

func (f *fakeStore) add(kind string, resID uuid.UUID, at time.Time) uuid.UUID {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, _ := json.Marshal(notify.Payload{To: notify.Recipient{UserID: "u_1"}, Data: map[string]any{"reservation_id": resID.String()}})
	id := uuid.Must(uuid.NewV7())
	f.rows[id] = &row{
		n:      domain.Notification{ID: id, ReservationID: resID, Kind: kind, SendAt: at, Payload: p, Status: domain.NotificationPending},
		nextAt: at,
	}
	return id
}

func (f *fakeStore) ClaimDueNotifications(_ context.Context, now time.Time, limit int) ([]domain.Notification, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []domain.Notification
	for _, r := range f.rows {
		if r.n.Status == domain.NotificationPending && !r.nextAt.After(now) && len(out) < limit {
			r.n.Attempts++
			r.nextAt = now.Add(time.Second)
			out = append(out, r.n)
		}
	}
	return out, nil
}

func (f *fakeStore) FinishNotification(_ context.Context, id uuid.UUID, st domain.NotificationStatus, ext, reason string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.rows[id]
	r.n.Status, r.externalID, r.reason = st, ext, reason
	return nil
}

func (f *fakeStore) NoteNotificationError(_ context.Context, id uuid.UUID, lastErr string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rows[id].reason = lastErr
	return nil
}

func (f *fakeStore) Reservation(_ context.Context, id uuid.UUID) (domain.Reservation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.reservations[id]
	if !ok {
		return domain.Reservation{}, domain.ErrNotFound
	}
	return r, nil
}

func (f *fakeStore) get(id uuid.UUID) row {
	f.mu.Lock()
	defer f.mu.Unlock()
	return *f.rows[id]
}

func newJob(s *fakeStore, n notify.Notifier, c clock.Clock) *Job {
	return New(s, n, c, slog.New(slog.DiscardHandler))
}

func TestRun_SendsDueAndLeavesTheRest(t *testing.T) {
	t.Parallel()
	s, rec, clk := newFakeStore(), notify.NewRecording(), clock.NewManual(t0)
	now := s.add(domain.KindBookingConfirmed, uuid.New(), t0)
	later := s.add(domain.KindBookingConfirmed, uuid.New(), t0.Add(time.Hour))

	res, err := newJob(s, rec, clk).Run(t.Context())
	if err != nil || res != (Result{Sent: 1}) {
		t.Fatalf("run = %+v, %v", res, err)
	}
	if r := s.get(now); r.n.Status != domain.NotificationSent || r.externalID != "rec:"+now.String() {
		t.Errorf("due row = %+v", r)
	}
	if s.get(later).n.Status != domain.NotificationPending {
		t.Error("a message not yet due was sent")
	}
	if m := rec.Sent(); len(m) != 1 || m[0].ID != now || m[0].To.UserID != "u_1" {
		t.Errorf("sent = %+v", m)
	}
}

// N7: a reminder whose reservation moved on is SKIPPED, not sent.
func TestRun_SkipsStaleReminders(t *testing.T) {
	t.Parallel()
	s, rec, clk := newFakeStore(), notify.NewRecording(), clock.NewManual(t0)
	canceled, paid, pending := uuid.New(), uuid.New(), uuid.New()
	s.reservations[canceled] = domain.Reservation{ID: canceled, Status: domain.StatusCanceled}
	s.reservations[paid] = domain.Reservation{ID: paid, Status: domain.StatusPaid}
	s.reservations[pending] = domain.Reservation{ID: pending, Status: domain.StatusPending}

	checkinCanceled := s.add(domain.KindCheckinReminder, canceled, t0)
	checkinPaid := s.add(domain.KindCheckinReminder, paid, t0)
	holdPaid := s.add(domain.KindHoldExpiring, paid, t0)
	holdPending := s.add(domain.KindHoldExpiring, pending, t0)
	cancelled := s.add(domain.KindBookingCancelled, canceled, t0) // not a reminder: always sent

	res, err := newJob(s, rec, clk).Run(t.Context())
	if err != nil || res != (Result{Sent: 3, Skipped: 2}) {
		t.Fatalf("run = %+v, %v", res, err)
	}
	for id, want := range map[uuid.UUID]domain.NotificationStatus{
		checkinCanceled: domain.NotificationSkipped,
		checkinPaid:     domain.NotificationSent,
		holdPaid:        domain.NotificationSkipped,
		holdPending:     domain.NotificationSent,
		cancelled:       domain.NotificationSent,
	} {
		if got := s.get(id); got.n.Status != want {
			t.Errorf("%s %s = %s (%s), want %s", got.n.Kind, id, got.n.Status, got.reason, want)
		}
	}
}

func TestRun_RetriesThenFails(t *testing.T) {
	t.Parallel()
	s, rec, clk := newFakeStore(), notify.NewRecording(), clock.NewManual(t0)
	id := s.add(domain.KindBookingConfirmed, uuid.New(), t0)
	rec.FailNext(MaxAttempts, false)
	job := newJob(s, rec, clk)

	for i := 1; i < MaxAttempts; i++ {
		res, err := job.Run(t.Context())
		if err != nil || res != (Result{Retrying: 1}) {
			t.Fatalf("try %d = %+v, %v", i, res, err)
		}
		if r := s.get(id); r.n.Status != domain.NotificationPending || r.reason == "" {
			t.Fatalf("after try %d: %+v", i, r)
		}
		clk.Advance(time.Second)
	}
	res, err := job.Run(t.Context())
	if err != nil || res != (Result{Failed: 1}) {
		t.Fatalf("last try = %+v, %v", res, err)
	}
	if s.get(id).n.Status != domain.NotificationFailed || len(rec.Sent()) != 0 {
		t.Errorf("after the last try: %+v", s.get(id))
	}
}

func TestRun_PermanentFailureFailsAtOnce(t *testing.T) {
	t.Parallel()
	s, rec, clk := newFakeStore(), notify.NewRecording(), clock.NewManual(t0)
	id := s.add(domain.KindBookingConfirmed, uuid.New(), t0)
	rec.FailNext(1, true)
	res, err := newJob(s, rec, clk).Run(t.Context())
	if err != nil || res != (Result{Failed: 1}) || s.get(id).n.Status != domain.NotificationFailed {
		t.Errorf("run = %+v, %v; row %+v", res, err, s.get(id))
	}
}

func TestRun_UnreadableReservationIsRetried(t *testing.T) {
	t.Parallel()
	s, rec, clk := newFakeStore(), notify.NewRecording(), clock.NewManual(t0)
	id := s.add(domain.KindCheckinReminder, uuid.New(), t0) // no such reservation
	res, err := newJob(s, rec, clk).Run(t.Context())
	if err != nil || res != (Result{Retrying: 1}) {
		t.Fatalf("run = %+v, %v", res, err)
	}
	if r := s.get(id); r.n.Status != domain.NotificationPending || r.reason == "" {
		t.Errorf("row = %+v", r)
	}
}
