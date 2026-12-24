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

// reservationColumns is the SELECT list scanReservation reads, in order.
const reservationColumns = `
id, hotel_id, room_type_id, check_in, check_out, rooms, guest_id, guest_name, guest_email, guest_phone,
status, amount_paise, currency, hold_expires_at, payment_provider, payment_order_id, payment_id,
paid_at, canceled_at, cancel_reason, refund_paise, refund_id, refunded_at,
idempotency_key, request_hash, source, waitlist_entry_id, created_at, updated_at`

// insertReservationSQL is the FIRST write of the hold transaction (N2). If
// another transaction holds an uncommitted row with the same key, this blocks
// until it ends; if that one committed, DO NOTHING returns no row and the
// caller replays it. hold_expires_at comes from the database's now(), the same
// clock the expiry job compares against.
const insertReservationSQL = `
INSERT INTO reservations (id, hotel_id, room_type_id, check_in, check_out, rooms, guest_id, guest_name,
                          guest_email, guest_phone, status, amount_paise, currency, hold_expires_at,
                          idempotency_key, request_hash, source, waitlist_entry_id)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, 'PENDING', $11, $12,
        now() + make_interval(secs => $13), $14, $15, $16, $17)
ON CONFLICT (guest_id, idempotency_key) DO NOTHING
RETURNING ` + reservationColumns

// InsertReservation inserts r as PENDING, unpaid for at most holdTTL, and
// returns the stored row. inserted is false when a reservation with the same
// (guest_id, idempotency_key) already exists: the caller rolls back and
// replays it.
func (t *Tx) InsertReservation(ctx context.Context, r domain.Reservation, holdTTL time.Duration) (domain.Reservation, bool, error) {
	row := t.tx.QueryRow(ctx, insertReservationSQL,
		r.ID, r.HotelID, r.RoomTypeID, r.CheckIn.Time(), r.CheckOut.Time(), r.Rooms, r.GuestID, r.Guest.Name,
		nullText(r.Guest.Email), nullText(r.Guest.Phone), r.AmountPaise, r.Currency,
		holdTTL.Seconds(), r.IdempotencyKey, r.RequestHash, r.Source, nullUUID(r.WaitlistEntryID),
	)
	got, err := scanReservation(row)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return domain.Reservation{}, false, nil
	case err != nil:
		return domain.Reservation{}, false, fmt.Errorf("insert reservation %s: %w", r.ID, mapErr(err))
	}
	return got, true, nil
}

// reservationByKeySQL uses the UNIQUE (guest_id, idempotency_key) index.
const reservationByKeySQL = `SELECT ` + reservationColumns + `
  FROM reservations WHERE guest_id = $1 AND idempotency_key = $2`

// ReservationByKey returns the guest's reservation made with key, or
// domain.ErrNotFound.
func (s *Store) ReservationByKey(ctx context.Context, guestID, key string) (domain.Reservation, error) {
	r, err := scanReservation(s.pool.QueryRow(ctx, reservationByKeySQL, guestID, key))
	if err != nil {
		return domain.Reservation{}, fmt.Errorf("reservation by key: %w", mapErr(err))
	}
	return r, nil
}

const reservationSQL = `SELECT ` + reservationColumns + ` FROM reservations WHERE id = $1`

// Reservation returns one reservation, or domain.ErrNotFound.
func (s *Store) Reservation(ctx context.Context, id uuid.UUID) (domain.Reservation, error) {
	r, err := scanReservation(s.pool.QueryRow(ctx, reservationSQL, id))
	if err != nil {
		return domain.Reservation{}, fmt.Errorf("reservation %s: %w", id, mapErr(err))
	}
	return r, nil
}

// reservationsForGuestSQL uses reservations_guest (guest_id, created_at DESC).
const reservationsForGuestSQL = `SELECT ` + reservationColumns + `
  FROM reservations WHERE guest_id = $1
 ORDER BY created_at DESC, id DESC
 LIMIT $2`

// ReservationsForGuest returns the guest's most recent reservations, newest
// first, at most limit.
func (s *Store) ReservationsForGuest(ctx context.Context, guestID string, limit int) ([]domain.Reservation, error) {
	rows, err := s.pool.Query(ctx, reservationsForGuestSQL, guestID, limit)
	if err != nil {
		return nil, fmt.Errorf("reservations of guest: %w", mapErr(err))
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.Reservation, error) {
		return scanReservation(row)
	})
	if err != nil {
		return nil, fmt.Errorf("reservations of guest: %w", mapErr(err))
	}
	return out, nil
}

// scanner is what pgx.Row and pgx.CollectableRow have in common.
type scanner interface {
	Scan(dest ...any) error
}

func scanReservation(row scanner) (domain.Reservation, error) {
	var (
		r                                  domain.Reservation
		checkIn, checkOut                  time.Time
		email, phone                       *string
		provider, orderID, paymentID       *string
		cancelReason, refundID             *string
		refundPaise                        *int64
		status                             string
		holdExpires, paid, canceled, refnd *time.Time
		entry                              uuid.NullUUID
	)
	err := row.Scan(
		&r.ID, &r.HotelID, &r.RoomTypeID, &checkIn, &checkOut, &r.Rooms, &r.GuestID, &r.Guest.Name, &email, &phone,
		&status, &r.AmountPaise, &r.Currency, &holdExpires, &provider, &orderID, &paymentID,
		&paid, &canceled, &cancelReason, &refundPaise, &refundID, &refnd,
		&r.IdempotencyKey, &r.RequestHash, &r.Source, &entry, &r.CreatedAt, &r.UpdatedAt,
	)
	if err != nil {
		return domain.Reservation{}, err
	}
	r.CheckIn, r.CheckOut = domain.DateFromTime(checkIn), domain.DateFromTime(checkOut)
	r.Guest.Email, r.Guest.Phone = deref(email), deref(phone)
	r.Status = domain.ReservationStatus(status)
	r.HoldExpiresAt = derefTime(holdExpires)
	r.PaymentProvider, r.PaymentOrderID, r.PaymentID = deref(provider), deref(orderID), deref(paymentID)
	r.PaidAt, r.CanceledAt, r.RefundedAt = derefTime(paid), derefTime(canceled), derefTime(refnd)
	r.CancelReason, r.RefundID = deref(cancelReason), deref(refundID)
	if refundPaise != nil {
		r.RefundPaise = *refundPaise
	}
	if entry.Valid {
		r.WaitlistEntryID = entry.UUID
	}
	return r, nil
}

// nullText maps "" to SQL NULL.
func nullText(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// nullUUID maps uuid.Nil to SQL NULL.
func nullUUID(id uuid.UUID) uuid.NullUUID {
	return uuid.NullUUID{UUID: id, Valid: id != uuid.Nil}
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func derefTime(p *time.Time) time.Time {
	if p == nil {
		return time.Time{}
	}
	return *p
}
