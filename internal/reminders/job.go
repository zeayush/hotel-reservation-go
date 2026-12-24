// Package reminders is the job that sends queued notifications (F20, N7,
// IMPLEMENTATION_PLAN.md §7). Messages are queued by the transaction that
// made the change, payload frozen (N8); this job sends the due ones with a
// notify.Notifier, after checking that a reminder still makes sense.
package reminders

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/notify"
	"github.com/zeayush/hotel-reservation-go/internal/platform/clock"
	"github.com/zeayush/hotel-reservation-go/internal/platform/logging"
)

// MaxAttempts is how many tries a message gets before it is FAILED.
const MaxAttempts = 5

// batch is how many due messages one run claims.
const batch = 100

// Store is what the job needs. *postgres.Store satisfies it.
type Store interface {
	// ClaimDueNotifications returns due messages with this try already
	// counted and the next one scheduled.
	ClaimDueNotifications(ctx context.Context, now time.Time, limit int) ([]domain.Notification, error)
	FinishNotification(ctx context.Context, id uuid.UUID, status domain.NotificationStatus, externalID, reason string) error
	NoteNotificationError(ctx context.Context, id uuid.UUID, lastErr string) error
	Reservation(ctx context.Context, id uuid.UUID) (domain.Reservation, error)
}

// Job sends due notifications.
type Job struct {
	store    Store
	notifier notify.Notifier
	clock    clock.Clock
	log      *slog.Logger
}

// New returns a Job. It panics on a missing dependency: a wiring bug.
func New(s Store, n notify.Notifier, c clock.Clock, log *slog.Logger) *Job {
	if s == nil || n == nil || c == nil || log == nil {
		panic("reminders.New: missing dependency")
	}
	return &Job{store: s, notifier: n, clock: c, log: log}
}

// Result counts one run's outcomes.
type Result struct {
	Sent, Skipped, Failed, Retrying int
}

// Run sends every message due now, at most one batch. A send that fails
// stays PENDING for the next try its claim scheduled, unless it was permanent
// or the last try (FAILED).
func (j *Job) Run(ctx context.Context) (Result, error) {
	due, err := j.store.ClaimDueNotifications(ctx, j.clock.Now(), batch)
	if err != nil {
		return Result{}, fmt.Errorf("reminders: %w", err)
	}
	var res Result
	for _, n := range due {
		if err := j.one(ctx, n, &res); err != nil {
			return res, fmt.Errorf("reminders: notification %s: %w", n.ID, err)
		}
	}
	return res, nil
}

func (j *Job) one(ctx context.Context, n domain.Notification, res *Result) error {
	reason, err := j.stale(ctx, n)
	if err != nil {
		if n.Attempts >= MaxAttempts {
			res.Failed++
			return j.store.FinishNotification(ctx, n.ID, domain.NotificationFailed, "", err.Error())
		}
		res.Retrying++
		return j.store.NoteNotificationError(ctx, n.ID, err.Error())
	}
	if reason != "" {
		res.Skipped++
		return j.store.FinishNotification(ctx, n.ID, domain.NotificationSkipped, "", reason)
	}

	var p notify.Payload
	if err := json.Unmarshal(n.Payload, &p); err != nil {
		res.Failed++
		return j.store.FinishNotification(ctx, n.ID, domain.NotificationFailed, "", "unreadable payload: "+err.Error())
	}
	ext, err := j.notifier.Send(ctx, notify.Message{ID: n.ID, Kind: n.Kind, Payload: p})
	switch {
	case err == nil:
		res.Sent++
		return j.store.FinishNotification(ctx, n.ID, domain.NotificationSent, ext, "")
	case errors.Is(err, notify.ErrPermanent) || n.Attempts >= MaxAttempts:
		res.Failed++
		j.log.WarnContext(ctx, "notification failed for good",
			slog.String("kind", n.Kind), slog.String("id", n.ID.String()), slog.Int("attempts", n.Attempts), logging.Err(err))
		return j.store.FinishNotification(ctx, n.ID, domain.NotificationFailed, "", err.Error())
	default:
		res.Retrying++
		return j.store.NoteNotificationError(ctx, n.ID, err.Error())
	}
}

// stale returns why a reminder no longer applies (N7): a check-in reminder
// for a reservation that isn't PAID any more, a payment reminder for one that
// isn't PENDING. Other messages report something that happened, and always go.
func (j *Job) stale(ctx context.Context, n domain.Notification) (string, error) {
	var want domain.ReservationStatus
	switch n.Kind {
	case domain.KindCheckinReminder:
		want = domain.StatusPaid
	case domain.KindHoldExpiring:
		want = domain.StatusPending
	default:
		return "", nil
	}
	r, err := j.store.Reservation(ctx, n.ReservationID)
	if err != nil {
		return "", err
	}
	if r.Status != want {
		return fmt.Sprintf("reservation is %s, not %s", r.Status, want), nil
	}
	return "", nil
}
