package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

// Queued notifications (F20, N7, N8, §7).

const notificationColumns = `
id, reservation_id, waitlist_entry_id, kind, send_at, payload, status, attempts, external_id, last_error, created_at`

// queueNotificationSQL queues one message, due at send_at. notifications_once
// makes it at most once per (reservation, entry, kind): a replayed or retried
// transaction can't queue a second copy.
const queueNotificationSQL = `
INSERT INTO notifications (id, reservation_id, waitlist_entry_id, kind, send_at, payload, next_attempt_at)
VALUES ($1, $2, $3, $4, $5, $6::jsonb, $5)
ON CONFLICT ON CONSTRAINT notifications_once DO NOTHING`

// QueueNotification queues n in the caller's transaction, so it exists if and
// only if the change it reports commits. A duplicate is ignored.
func (t *Tx) QueueNotification(ctx context.Context, n domain.Notification) error {
	_, err := t.tx.Exec(ctx, queueNotificationSQL,
		n.ID, nullUUID(n.ReservationID), nullUUID(n.WaitlistEntryID), n.Kind, n.SendAt, string(n.Payload))
	if err != nil {
		return fmt.Errorf("queue %s notification: %w", n.Kind, mapErr(err))
	}
	return nil
}

// claimDueNotificationsSQL takes up to $2 due messages and pushes each one's
// next try out (5s, 10s, 20s … capped at 10m), so a crash mid-send retries it
// and a second API process skips it. Uses notifications_due.
const claimDueNotificationsSQL = `
UPDATE notifications
   SET attempts        = attempts + 1,
       next_attempt_at = $1::timestamptz
                         + least(interval '5 seconds' * power(2, least(attempts, 7)), interval '10 minutes')
 WHERE id IN (
         SELECT id FROM notifications
          WHERE status = 'PENDING' AND next_attempt_at <= $1
          ORDER BY next_attempt_at
          LIMIT $2
            FOR UPDATE SKIP LOCKED)
RETURNING ` + notificationColumns

// ClaimDueNotifications returns up to limit messages due at now, attempts
// already counted.
func (s *Store) ClaimDueNotifications(ctx context.Context, now time.Time, limit int) ([]domain.Notification, error) {
	rows, err := s.pool.Query(ctx, claimDueNotificationsSQL, now, limit)
	if err != nil {
		return nil, fmt.Errorf("claim due notifications: %w", mapErr(err))
	}
	out, err := pgx.CollectRows(rows, scanNotification)
	if err != nil {
		return nil, fmt.Errorf("claim due notifications: %w", mapErr(err))
	}
	return out, nil
}

const finishNotificationSQL = `
UPDATE notifications SET status = $2::text::notification_status, external_id = $3, last_error = $4
 WHERE id = $1 AND status = 'PENDING'`

// FinishNotification moves a PENDING message to SENT, SKIPPED or FAILED.
// externalID is the provider's ID (SENT); reason is why it was skipped or the
// last error.
func (s *Store) FinishNotification(ctx context.Context, id uuid.UUID, status domain.NotificationStatus, externalID, reason string) error {
	if _, err := s.pool.Exec(ctx, finishNotificationSQL, id, string(status), nullText(externalID), nullText(reason)); err != nil {
		return fmt.Errorf("finish notification %s: %w", id, mapErr(err))
	}
	return nil
}

const noteNotificationErrorSQL = `UPDATE notifications SET last_error = $2 WHERE id = $1 AND status = 'PENDING'`

// NoteNotificationError records a retryable failure; the message stays
// PENDING until the next_attempt_at its claim set.
func (s *Store) NoteNotificationError(ctx context.Context, id uuid.UUID, lastErr string) error {
	if _, err := s.pool.Exec(ctx, noteNotificationErrorSQL, id, lastErr); err != nil {
		return fmt.Errorf("note notification error %s: %w", id, mapErr(err))
	}
	return nil
}

func scanNotification(row pgx.CollectableRow) (domain.Notification, error) {
	var (
		n                 domain.Notification
		res, entry        uuid.NullUUID
		status            string
		external, lastErr *string
	)
	err := row.Scan(&n.ID, &res, &entry, &n.Kind, &n.SendAt, &n.Payload, &status, &n.Attempts, &external, &lastErr, &n.CreatedAt)
	if res.Valid {
		n.ReservationID = res.UUID
	}
	if entry.Valid {
		n.WaitlistEntryID = entry.UUID
	}
	n.Status = domain.NotificationStatus(status)
	n.ExternalID, n.LastError = deref(external), deref(lastErr)
	return n, err
}
