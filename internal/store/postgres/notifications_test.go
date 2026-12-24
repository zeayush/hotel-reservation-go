package postgres

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

func queue(t *testing.T, s *Store, n domain.Notification) {
	t.Helper()
	if err := s.WithTx(t.Context(), func(tx *Tx) error { return tx.QueueNotification(t.Context(), n) }); err != nil {
		t.Fatal(err)
	}
}

func TestNotifications_QueueOnceClaimFinish(t *testing.T) {
	t.Parallel()
	s, pool, _, rt := fixture(t)
	ctx := t.Context()
	r := held(t, s, newReservation(rt, "u_1", "k"), 10*time.Minute)
	now := time.Now().UTC().Truncate(time.Microsecond)

	first := domain.Notification{
		ID: uuid.Must(uuid.NewV7()), ReservationID: r.ID, Kind: domain.KindBookingHeld, SendAt: now,
		Payload: json.RawMessage(`{"to":{"user_id":"u_1"},"data":{"reservation_id":"x"}}`),
	}
	queue(t, s, first)
	dup := first
	dup.ID = uuid.Must(uuid.NewV7())
	queue(t, s, dup) // notifications_once: ignored
	later := domain.Notification{
		ID: uuid.Must(uuid.NewV7()), ReservationID: r.ID, Kind: domain.KindHoldExpiring, SendAt: now.Add(time.Hour),
		Payload: json.RawMessage(`{}`),
	}
	queue(t, s, later)

	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM notifications`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("%d rows (%v), want 2: the duplicate is ignored", n, err)
	}

	due, err := s.ClaimDueNotifications(ctx, now, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 1 || due[0].ID != first.ID || due[0].Attempts != 1 || due[0].Status != domain.NotificationPending ||
		due[0].ReservationID != r.ID || due[0].WaitlistEntryID != uuid.Nil {
		t.Fatalf("claimed %+v, want the due one with attempts 1", due)
	}
	var p map[string]any
	if err := json.Unmarshal(due[0].Payload, &p); err != nil || p["to"] == nil {
		t.Errorf("payload %s: %v", due[0].Payload, err)
	}

	// Claimed: not due again until its backoff (5s) has passed.
	if again, _ := s.ClaimDueNotifications(ctx, now.Add(4*time.Second), 10); len(again) != 0 {
		t.Errorf("claimed again inside the backoff: %+v", again)
	}
	if err := s.NoteNotificationError(ctx, first.ID, "boom"); err != nil {
		t.Fatal(err)
	}
	again, err := s.ClaimDueNotifications(ctx, now.Add(6*time.Second), 10)
	if err != nil || len(again) != 1 || again[0].Attempts != 2 || again[0].LastError != "boom" {
		t.Fatalf("after the backoff: %+v, %v", again, err)
	}

	if err := s.FinishNotification(ctx, first.ID, domain.NotificationSent, "ext-1", ""); err != nil {
		t.Fatal(err)
	}
	// A finished row is not claimed, and finishing it again changes nothing.
	if err := s.FinishNotification(ctx, first.ID, domain.NotificationFailed, "", "late"); err != nil {
		t.Fatal(err)
	}
	var status, ext string
	if err := pool.QueryRow(ctx, `SELECT status::text, external_id FROM notifications WHERE id = $1`, first.ID).Scan(&status, &ext); err != nil {
		t.Fatal(err)
	}
	if status != "SENT" || ext != "ext-1" {
		t.Errorf("row = %s %s, want SENT ext-1", status, ext)
	}
	if due, _ := s.ClaimDueNotifications(ctx, now.Add(time.Minute), 10); len(due) != 0 {
		t.Errorf("claimed %+v; the sent one is done and the other not due", due)
	}
}
