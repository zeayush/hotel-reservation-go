package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

// A reservation's life after the hold (§6.2–6.5). Every state change is a
// conditional UPDATE on the expected status (§16.7) that returns the new row:
// no row means another writer moved it first, and the caller re-reads.

// queryReservation runs a statement that returns one reservation row. ok is
// false when it matched no row.
func queryReservation(ctx context.Context, q interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}, what, sql string, args ...any,
) (domain.Reservation, bool, error) {
	r, err := scanReservation(q.QueryRow(ctx, sql, args...))
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return domain.Reservation{}, false, nil
	case err != nil:
		return domain.Reservation{}, false, fmt.Errorf("%s: %w", what, mapErr(err))
	}
	return r, true, nil
}

// setPaymentOrderSQL records the provider order of an unpaid hold, once.
const setPaymentOrderSQL = `
UPDATE reservations
   SET payment_provider = $2, payment_order_id = $3, updated_at = now()
 WHERE id = $1 AND status = 'PENDING' AND payment_order_id IS NULL
RETURNING ` + reservationColumns

// SetPaymentOrder stores the provider's order on a PENDING reservation that
// has none, and returns the row. If the reservation already has an order or
// is no longer PENDING, it returns the row unchanged; the caller compares.
func (s *Store) SetPaymentOrder(ctx context.Context, id uuid.UUID, provider, orderID string) (domain.Reservation, error) {
	r, ok, err := queryReservation(ctx, s.pool, "set payment order", setPaymentOrderSQL, id, provider, orderID)
	if err != nil || ok {
		return r, err
	}
	return s.Reservation(ctx, id)
}

// markPaidSQL is PENDING → PAID (§6.2).
const markPaidSQL = `
UPDATE reservations
   SET status = 'PAID', payment_id = $2, paid_at = now(), updated_at = now()
 WHERE id = $1 AND status = 'PENDING'
RETURNING ` + reservationColumns

// MarkPaid moves a PENDING reservation to PAID with the captured payment. ok
// is false if it is no longer PENDING.
func (t *Tx) MarkPaid(ctx context.Context, id uuid.UUID, paymentID string) (domain.Reservation, bool, error) {
	return queryReservation(ctx, t.tx, "mark paid", markPaidSQL, id, paymentID)
}

// rejectSQL is PENDING → REJECTED after a failed payment (§6.2).
const rejectSQL = `
UPDATE reservations
   SET status = 'REJECTED', cancel_reason = 'payment_failed', canceled_at = now(), updated_at = now()
 WHERE id = $1 AND status = 'PENDING'
RETURNING ` + reservationColumns

// Reject moves a PENDING reservation to REJECTED. ok is false if it is no
// longer PENDING. The caller releases its inventory in the same transaction.
func (t *Tx) Reject(ctx context.Context, id uuid.UUID) (domain.Reservation, bool, error) {
	return queryReservation(ctx, t.tx, "reject", rejectSQL, id)
}

// cancelSQL is PENDING or PAID → CANCELED (§6.3, §6.5). A refund owed is
// first tried inline after the commit, so the job's first try waits a minute
// (refund_next_at) rather than racing it. status is compared as text so the
// caller passes a plain string.
const cancelSQL = `
UPDATE reservations
   SET status = 'CANCELED', cancel_reason = $3, canceled_at = now(), refund_paise = $4,
       refund_next_at = CASE WHEN $4::bigint > 0 THEN now() + interval '1 minute' END,
       updated_at = now()
 WHERE id = $1 AND status::text = $2
RETURNING ` + reservationColumns

// Cancel moves a reservation from status from to CANCELED. refundPaise is nil
// for an unpaid reservation (nothing to refund), else what the policy granted.
// ok is false if the reservation is no longer in from. The caller releases its
// inventory in the same transaction.
func (t *Tx) Cancel(ctx context.Context, id uuid.UUID, from domain.ReservationStatus, reason string, refundPaise *int64) (domain.Reservation, bool, error) {
	return queryReservation(ctx, t.tx, "cancel", cancelSQL, id, string(from), reason, refundPaise)
}

// recordLatePaymentSQL records a payment that was captured after the
// reservation stopped being PENDING (N4): the whole amount is owed back. It
// matches only a reservation with no payment yet, so a payment is recorded
// once.
const recordLatePaymentSQL = `
UPDATE reservations
   SET payment_id = $2, paid_at = now(), refund_paise = amount_paise,
       refund_next_at = now() + interval '1 minute', updated_at = now()
 WHERE id = $1 AND status IN ('CANCELED', 'REJECTED') AND payment_id IS NULL
RETURNING ` + reservationColumns

// RecordLatePayment stores a late payment on a CANCELED or REJECTED
// reservation and marks its full amount as owed. ok is false if the
// reservation is in another state or already has a payment.
func (t *Tx) RecordLatePayment(ctx context.Context, id uuid.UUID, paymentID string) (domain.Reservation, bool, error) {
	return queryReservation(ctx, t.tx, "record late payment", recordLatePaymentSQL, id, paymentID)
}

// markRefundedSQL records the provider's refund (§6.3, N4, N5).
const markRefundedSQL = `
UPDATE reservations
   SET status = 'REFUNDED', refund_id = $2, refunded_at = now(), refund_next_at = NULL, updated_at = now()
 WHERE id = $1 AND status IN ('CANCELED', 'REJECTED') AND refund_paise > 0 AND refund_id IS NULL
RETURNING ` + reservationColumns

// MarkRefunded moves a reservation with a refund owed to REFUNDED. ok is false
// if nothing is owed any more (another attempt recorded it first).
func (t *Tx) MarkRefunded(ctx context.Context, id uuid.UUID, refundID string) (domain.Reservation, bool, error) {
	return queryReservation(ctx, t.tx, "mark refunded", markRefundedSQL, id, refundID)
}

// claimExpiredSQL takes the oldest unpaid hold past $1 (hold_expires_at +
// HOLD_GRACE before now), skipping rows another expiry run or a payment has
// locked (§6.5). Uses reservations_expiring.
const claimExpiredSQL = `
SELECT ` + reservationColumns + `
  FROM reservations
 WHERE status = 'PENDING' AND hold_expires_at < $1
 ORDER BY hold_expires_at
 LIMIT 1
   FOR UPDATE SKIP LOCKED`

// ClaimExpired locks one PENDING reservation whose hold ended before before.
// ok is false when there is none left to claim.
func (t *Tx) ClaimExpired(ctx context.Context, before time.Time) (domain.Reservation, bool, error) {
	return queryReservation(ctx, t.tx, "claim expired", claimExpiredSQL, before)
}

// releaseSlotsSQL gives a reservation's rooms back (§6.4). The CTE locks the
// nights in date order, the global lock order (§5.3); the version bump makes a
// booker that read the old row conflict and retry.
const releaseSlotsSQL = `
WITH n AS (
  SELECT room_type_id, stay_date
    FROM room_inventory
   WHERE room_type_id = $1 AND stay_date >= $2 AND stay_date < $3
   ORDER BY stay_date
     FOR UPDATE
)
UPDATE room_inventory ri
   SET total_reserved = ri.total_reserved - $4, version = ri.version + 1, updated_at = now()
  FROM n
 WHERE ri.room_type_id = n.room_type_id AND ri.stay_date = n.stay_date`

// ReleaseSlots takes rooms off total_reserved for each night of [from, to)
// and returns how many nights it changed. The caller checks that equals the
// nights of the stay.
func (t *Tx) ReleaseSlots(ctx context.Context, rt int64, from, to domain.Date, rooms int) (int64, error) {
	tag, err := t.tx.Exec(ctx, releaseSlotsSQL, rt, from.Time(), to.Time(), rooms)
	if err != nil {
		return 0, fmt.Errorf("release %d rooms of room type %d from %s: %w", rooms, rt, from, mapErr(err))
	}
	return tag.RowsAffected(), nil
}

// claimDueRefundsSQL takes up to $2 reservations whose refund is owed and due
// at $1, and pushes each one's next try out: 1m, 2m, 4m … capped at 1h (N5).
// Uses reservations_refund_due. SKIP LOCKED lets a second API process run the
// job too.
const claimDueRefundsSQL = `
UPDATE reservations
   SET refund_attempts = refund_attempts + 1,
       refund_next_at  = $1::timestamptz
                         + least(interval '1 minute' * power(2, least(refund_attempts, 6)), interval '1 hour'),
       updated_at      = now()
 WHERE id IN (
         SELECT id FROM reservations
          WHERE refund_paise > 0 AND refund_id IS NULL AND refund_next_at <= $1
          ORDER BY refund_next_at
          LIMIT $2
            FOR UPDATE SKIP LOCKED)
RETURNING ` + reservationColumns

// ClaimDueRefunds returns up to limit reservations whose refund is owed and
// due at now, after scheduling each one's next try.
func (s *Store) ClaimDueRefunds(ctx context.Context, now time.Time, limit int) ([]domain.Reservation, error) {
	rows, err := s.pool.Query(ctx, claimDueRefundsSQL, now, limit)
	if err != nil {
		return nil, fmt.Errorf("claim due refunds: %w", mapErr(err))
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.Reservation, error) {
		return scanReservation(row)
	})
	if err != nil {
		return nil, fmt.Errorf("claim due refunds: %w", mapErr(err))
	}
	return out, nil
}
