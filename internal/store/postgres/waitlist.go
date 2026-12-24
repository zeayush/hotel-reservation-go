package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

// Waitlist entries (F19, N6, §6.6). The entry row is last in the global lock
// order (§5.3): every statement that changes one runs after the reservation
// and inventory writes of its transaction.

const waitlistColumns = `
id, hotel_id, room_type_id, check_in, check_out, rooms, guest_id, guest_name, guest_email, guest_phone,
status, offered_reservation_id, created_at, updated_at`

// insertWaitlistEntrySQL joins the queue. waitlist_active allows one live
// entry per guest and stay: a second join matches nothing and the caller
// returns the live one.
const insertWaitlistEntrySQL = `
INSERT INTO waitlist_entries (id, hotel_id, room_type_id, check_in, check_out, rooms,
                              guest_id, guest_name, guest_email, guest_phone)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
ON CONFLICT (guest_id, room_type_id, check_in, check_out) WHERE status IN ('WAITING', 'OFFERED') DO NOTHING
RETURNING ` + waitlistColumns

// InsertWaitlistEntry adds e as WAITING. inserted is false if the guest
// already has a live entry for the stay.
func (t *Tx) InsertWaitlistEntry(ctx context.Context, e domain.WaitlistEntry) (domain.WaitlistEntry, bool, error) {
	got, err := scanWaitlistEntry(t.tx.QueryRow(ctx, insertWaitlistEntrySQL,
		e.ID, e.HotelID, e.RoomTypeID, e.CheckIn.Time(), e.CheckOut.Time(), e.Rooms,
		e.GuestID, e.Guest.Name, nullText(e.Guest.Email), nullText(e.Guest.Phone)))
	switch {
	case isNoRows(err):
		return domain.WaitlistEntry{}, false, nil
	case err != nil:
		return domain.WaitlistEntry{}, false, fmt.Errorf("join waitlist: %w", mapErr(err))
	}
	return got, true, nil
}

const activeWaitlistEntrySQL = `SELECT ` + waitlistColumns + `
  FROM waitlist_entries
 WHERE guest_id = $1 AND room_type_id = $2 AND check_in = $3 AND check_out = $4
   AND status IN ('WAITING', 'OFFERED')`

// ActiveWaitlistEntry returns the guest's live entry for the stay, or
// domain.ErrNotFound.
func (s *Store) ActiveWaitlistEntry(ctx context.Context, guestID string, rt int64, checkIn, checkOut domain.Date) (domain.WaitlistEntry, error) {
	e, err := scanWaitlistEntry(s.pool.QueryRow(ctx, activeWaitlistEntrySQL, guestID, rt, checkIn.Time(), checkOut.Time()))
	if err != nil {
		return domain.WaitlistEntry{}, fmt.Errorf("live waitlist entry: %w", mapErr(err))
	}
	return e, nil
}

const waitlistEntrySQL = `SELECT ` + waitlistColumns + ` FROM waitlist_entries WHERE id = $1`

// WaitlistEntry returns one entry, or domain.ErrNotFound.
func (s *Store) WaitlistEntry(ctx context.Context, id uuid.UUID) (domain.WaitlistEntry, error) {
	e, err := scanWaitlistEntry(s.pool.QueryRow(ctx, waitlistEntrySQL, id))
	if err != nil {
		return domain.WaitlistEntry{}, fmt.Errorf("waitlist entry %s: %w", id, mapErr(err))
	}
	return e, nil
}

// waitingEntriesSQL is the promoter's queue: WAITING entries of the room type
// whose stays overlap [$2, $3), oldest first. Uses waitlist_fifo.
const waitingEntriesSQL = `SELECT ` + waitlistColumns + `
  FROM waitlist_entries
 WHERE room_type_id = $1 AND status = 'WAITING' AND check_in < $3 AND check_out > $2
 ORDER BY created_at, id
 LIMIT $4`

// WaitingEntries returns up to limit WAITING entries of room type rt whose
// stays overlap [from, to), oldest first (FIFO).
func (s *Store) WaitingEntries(ctx context.Context, rt int64, from, to domain.Date, limit int) ([]domain.WaitlistEntry, error) {
	rows, err := s.pool.Query(ctx, waitingEntriesSQL, rt, from.Time(), to.Time(), limit)
	if err != nil {
		return nil, fmt.Errorf("waiting entries of room type %d: %w", rt, mapErr(err))
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.WaitlistEntry, error) {
		return scanWaitlistEntry(row)
	})
	if err != nil {
		return nil, fmt.Errorf("waiting entries of room type %d: %w", rt, mapErr(err))
	}
	return out, nil
}

const waitlistDemandSQL = `
SELECT room_type_id, min(check_in), max(check_out)
  FROM waitlist_entries
 WHERE status = 'WAITING'
 GROUP BY room_type_id
 ORDER BY room_type_id`

// WaitlistDemand returns, per room type with WAITING entries, the span of
// their stays.
func (s *Store) WaitlistDemand(ctx context.Context) ([]domain.WaitlistDemand, error) {
	rows, err := s.pool.Query(ctx, waitlistDemandSQL)
	if err != nil {
		return nil, fmt.Errorf("waitlist demand: %w", mapErr(err))
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.WaitlistDemand, error) {
		var (
			d        domain.WaitlistDemand
			from, to time.Time
		)
		err := row.Scan(&d.RoomTypeID, &from, &to)
		d.From, d.To = domain.DateFromTime(from), domain.DateFromTime(to)
		return d, err
	})
	if err != nil {
		return nil, fmt.Errorf("waitlist demand: %w", mapErr(err))
	}
	return out, nil
}

// markOfferedSQL is WAITING → OFFERED, in the offer's hold transaction (N6).
const markOfferedSQL = `
UPDATE waitlist_entries
   SET status = 'OFFERED', offered_reservation_id = $2, updated_at = now()
 WHERE id = $1 AND status = 'WAITING'`

// MarkOffered records that reservation resID holds a room for the entry. ok
// is false if the entry is no longer WAITING: the caller rolls the hold back.
func (t *Tx) MarkOffered(ctx context.Context, entryID, resID uuid.UUID) (bool, error) {
	tag, err := t.tx.Exec(ctx, markOfferedSQL, entryID, resID)
	if err != nil {
		return false, fmt.Errorf("mark entry %s offered: %w", entryID, mapErr(err))
	}
	return tag.RowsAffected() == 1, nil
}

// endOfferSQL moves an OFFERED entry on with its hold: FULFILLED (paid),
// EXPIRED (lapsed) or CANCELED.
const endOfferSQL = `
UPDATE waitlist_entries SET status = $2::text::waitlist_status, updated_at = now()
 WHERE id = $1 AND status = 'OFFERED'`

// EndOffer moves an OFFERED entry to status to. An entry no longer OFFERED
// is left alone.
func (t *Tx) EndOffer(ctx context.Context, entryID uuid.UUID, to domain.WaitlistStatus) error {
	if _, err := t.tx.Exec(ctx, endOfferSQL, entryID, string(to)); err != nil {
		return fmt.Errorf("end offer of entry %s: %w", entryID, mapErr(err))
	}
	return nil
}

// leaveWaitingSQL is WAITING → CANCELED: the guest left the queue.
const leaveWaitingSQL = `
UPDATE waitlist_entries SET status = 'CANCELED', updated_at = now()
 WHERE id = $1 AND status = 'WAITING'
RETURNING ` + waitlistColumns

// LeaveWaiting cancels a WAITING entry. ok is false if it is no longer
// WAITING.
func (s *Store) LeaveWaiting(ctx context.Context, id uuid.UUID) (domain.WaitlistEntry, bool, error) {
	e, err := scanWaitlistEntry(s.pool.QueryRow(ctx, leaveWaitingSQL, id))
	switch {
	case isNoRows(err):
		return domain.WaitlistEntry{}, false, nil
	case err != nil:
		return domain.WaitlistEntry{}, false, fmt.Errorf("leave waitlist %s: %w", id, mapErr(err))
	}
	return e, true, nil
}

const expireWaitingSQL = `
UPDATE waitlist_entries SET status = 'EXPIRED', updated_at = now()
 WHERE id = $1 AND status = 'WAITING'`

// ExpireWaiting expires a WAITING entry whose check-in has passed.
func (s *Store) ExpireWaiting(ctx context.Context, id uuid.UUID) error {
	if _, err := s.pool.Exec(ctx, expireWaitingSQL, id); err != nil {
		return fmt.Errorf("expire waitlist entry %s: %w", id, mapErr(err))
	}
	return nil
}

// SlotsForRoomType returns the slots of room type rt for [from, to), in date
// order, without locking: the waitlist's sold-out check is a snapshot.
func (s *Store) SlotsForRoomType(ctx context.Context, rt int64, from, to domain.Date) ([]domain.Slot, error) {
	rows, err := s.pool.Query(ctx, readSlotsSQL, rt, from.Time(), to.Time())
	if err != nil {
		return nil, fmt.Errorf("slots of room type %d: %w", rt, mapErr(err))
	}
	out, err := pgx.CollectRows(rows, scanSlot)
	if err != nil {
		return nil, fmt.Errorf("slots of room type %d: %w", rt, mapErr(err))
	}
	return out, nil
}

func scanWaitlistEntry(row scanner) (domain.WaitlistEntry, error) {
	var (
		e                 domain.WaitlistEntry
		checkIn, checkOut time.Time
		email, phone      *string
		status            string
		offered           uuid.NullUUID
	)
	err := row.Scan(&e.ID, &e.HotelID, &e.RoomTypeID, &checkIn, &checkOut, &e.Rooms, &e.GuestID, &e.Guest.Name,
		&email, &phone, &status, &offered, &e.CreatedAt, &e.UpdatedAt)
	if err != nil {
		return domain.WaitlistEntry{}, err
	}
	e.CheckIn, e.CheckOut = domain.DateFromTime(checkIn), domain.DateFromTime(checkOut)
	e.Guest.Email, e.Guest.Phone = deref(email), deref(phone)
	e.Status = domain.WaitlistStatus(status)
	if offered.Valid {
		e.OfferedReservationID = offered.UUID
	}
	return e, nil
}
