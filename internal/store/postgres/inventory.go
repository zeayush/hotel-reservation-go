package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

// upsertSlotsSQL creates or resizes one slot per night in [$2, $3] (inclusive).
// A night where the new total would be below the rooms already reserved is
// skipped: the DO UPDATE's WHERE is false, so the row is neither changed nor
// returned. Resizing bumps the version, so a booker that read the old row
// conflicts instead of writing over the change.
const upsertSlotsSQL = `
INSERT INTO room_inventory (room_type_id, stay_date, total_inventory)
SELECT $1, d::date, $4
  FROM generate_series($2::date, $3::date, interval '1 day') AS d
ON CONFLICT (room_type_id, stay_date) DO UPDATE
   SET total_inventory = EXCLUDED.total_inventory,
       version         = room_inventory.version + 1,
       updated_at      = now()
 WHERE room_inventory.total_reserved <= EXCLUDED.total_inventory
RETURNING stay_date`

// UpsertSlots creates or resizes the slots of room type rt for every night from
// first to last, inclusive, and returns the nights it wrote. Nights it didn't
// return were skipped because more rooms are reserved than total. A missing room
// type is domain.ErrNotFound.
func (s *Store) UpsertSlots(ctx context.Context, rt int64, first, last domain.Date, total int) ([]domain.Date, error) {
	rows, err := s.pool.Query(ctx, upsertSlotsSQL, rt, first.Time(), last.Time(), total)
	if err != nil {
		return nil, fmt.Errorf("upsert slots of room type %d: %w", rt, mapErr(err))
	}
	written, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.Date, error) {
		var t time.Time
		err := row.Scan(&t)
		return domain.DateFromTime(t), err
	})
	if err != nil {
		return nil, fmt.Errorf("upsert slots of room type %d: %w", rt, mapErr(err))
	}
	return written, nil
}

// patchSlotSQL sets one night's total, unless it would drop below the rooms
// already reserved. It returns the previous total, so the caller knows whether
// inventory grew (and the waitlist should run). The CTE's FOR UPDATE makes the
// read and the write one step.
const patchSlotSQL = `
WITH prev AS (
  SELECT total_inventory
    FROM room_inventory
   WHERE room_type_id = $1 AND stay_date = $2
     FOR UPDATE
)
UPDATE room_inventory ri
   SET total_inventory = $3, version = ri.version + 1, updated_at = now()
  FROM prev
 WHERE ri.room_type_id = $1 AND ri.stay_date = $2
   AND ri.total_reserved <= $3
RETURNING prev.total_inventory`

const slotExistsSQL = `
SELECT true FROM room_inventory WHERE room_type_id = $1 AND stay_date = $2`

// PatchSlot sets the total inventory of one night and returns the previous
// total. A night with no slot is domain.ErrNotFound; a total below the rooms
// already reserved is domain.ErrBelowReserved.
func (s *Store) PatchSlot(ctx context.Context, rt int64, night domain.Date, total int) (int, error) {
	var prev int
	err := s.pool.QueryRow(ctx, patchSlotSQL, rt, night.Time(), total).Scan(&prev)
	if err == nil {
		return prev, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return 0, fmt.Errorf("patch slot %d/%s: %w", rt, night, mapErr(err))
	}
	// No row updated: missing, or below reserved. Tell them apart.
	var exists bool
	err = s.pool.QueryRow(ctx, slotExistsSQL, rt, night.Time()).Scan(&exists)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return 0, fmt.Errorf("slot %d/%s: %w", rt, night, domain.ErrNotFound)
	case err != nil:
		return 0, fmt.Errorf("patch slot %d/%s: %w", rt, night, mapErr(err))
	}
	return 0, fmt.Errorf("slot %d/%s: %w", rt, night, domain.ErrBelowReserved)
}

// slotsForHotelSQL uses room_types_hotel, then the room_inventory primary key
// range per room type.
const slotsForHotelSQL = `
SELECT ri.room_type_id, ri.stay_date, ri.total_inventory, ri.total_reserved, ri.version
  FROM room_inventory ri
  JOIN room_types rt ON rt.id = ri.room_type_id
 WHERE rt.hotel_id = $1
   AND ri.stay_date >= $2 AND ri.stay_date < $3
 ORDER BY ri.room_type_id, ri.stay_date`

// SlotsForHotel returns the slots of every room type of the hotel for the nights
// [checkIn, checkOut), ordered by room type and date. Nights with no slot are
// absent. It reads committed rows without locking: availability is a snapshot,
// and the hold path re-checks.
func (s *Store) SlotsForHotel(ctx context.Context, hotelID int64, checkIn, checkOut domain.Date) ([]domain.Slot, error) {
	rows, err := s.pool.Query(ctx, slotsForHotelSQL, hotelID, checkIn.Time(), checkOut.Time())
	if err != nil {
		return nil, fmt.Errorf("slots of hotel %d: %w", hotelID, mapErr(err))
	}
	out, err := pgx.CollectRows(rows, scanSlot)
	if err != nil {
		return nil, fmt.Errorf("slots of hotel %d: %w", hotelID, mapErr(err))
	}
	return out, nil
}

// readSlotsSQL is a primary-key range scan. It is a plain SELECT, not FOR
// UPDATE, on purpose: a row lock here would make layer 2 a pessimistic lock,
// make the version column pointless, and hide the A2 demo.
const readSlotsSQL = `
SELECT room_type_id, stay_date, total_inventory, total_reserved, version
  FROM room_inventory
 WHERE room_type_id = $1 AND stay_date >= $2 AND stay_date < $3
 ORDER BY stay_date`

// ReadSlots returns the slots of room type rt for the nights [from, to), in
// date order. Nights with no slot are absent.
func (t *Tx) ReadSlots(ctx context.Context, rt int64, from, to domain.Date) ([]domain.Slot, error) {
	rows, err := t.tx.Query(ctx, readSlotsSQL, rt, from.Time(), to.Time())
	if err != nil {
		return nil, fmt.Errorf("read slots of room type %d: %w", rt, mapErr(err))
	}
	out, err := pgx.CollectRows(rows, scanSlot)
	if err != nil {
		return nil, fmt.Errorf("read slots of room type %d: %w", rt, mapErr(err))
	}
	return out, nil
}

// reserveSlotsSQL is layer 2 (PLAN.md §5 step 7). Each night matches only if
// its version is still the one read and the rooms still fit. Under READ
// COMMITTED, a writer that blocked on another's row lock re-evaluates this
// WHERE against the committed row, so the second of two racing writers matches
// nothing. The unnest arrays pair element by element: build both from one
// sorted slice.
const reserveSlotsSQL = `
UPDATE room_inventory ri
   SET total_reserved = ri.total_reserved + $3, version = ri.version + 1, updated_at = now()
  FROM unnest($2::date[], $4::bigint[]) AS u(stay_date, expected_version)
 WHERE ri.room_type_id = $1 AND ri.stay_date = u.stay_date
   AND ri.version = u.expected_version
   AND ri.total_reserved + $3 <= ri.total_inventory`

// ReserveSlots adds rooms to total_reserved on each night whose version still
// equals the paired expected version, and returns how many nights it updated.
// Fewer than len(nights) is a version conflict: a 0-row match is not an error,
// so RowsAffected is the only signal, and the caller must roll back.
func (t *Tx) ReserveSlots(ctx context.Context, rt int64, nights []domain.Date, versions []int64, rooms int) (int64, error) {
	if len(nights) != len(versions) {
		return 0, fmt.Errorf("reserve slots: %d nights but %d versions", len(nights), len(versions))
	}
	dates := make([]time.Time, len(nights))
	for i, d := range nights {
		dates[i] = d.Time()
	}
	tag, err := t.tx.Exec(ctx, reserveSlotsSQL, rt, dates, rooms, versions)
	if err != nil {
		return 0, fmt.Errorf("reserve %d nights of room type %d: %w", len(nights), rt, mapErr(err))
	}
	return tag.RowsAffected(), nil
}

// naiveReserveSQL is the naive strategy's write: the value computed from a
// stale read, written back with no version check and no bound. Demo only.
// The CHECK passes (each write is valid on its own); the invariant check
// catches the lost update.
const naiveReserveSQL = `
UPDATE room_inventory ri
   SET total_reserved = u.reserved, updated_at = now()
  FROM unnest($2::date[], $3::bigint[]) AS u(stay_date, reserved)
 WHERE ri.room_type_id = $1 AND ri.stay_date = u.stay_date`

// NaiveReserve sets total_reserved of each night to the paired value.
func (t *Tx) NaiveReserve(ctx context.Context, rt int64, nights []domain.Date, reserved []int64) error {
	if len(nights) != len(reserved) {
		return fmt.Errorf("naive reserve: %d nights but %d values", len(nights), len(reserved))
	}
	dates := make([]time.Time, len(nights))
	for i, d := range nights {
		dates[i] = d.Time()
	}
	if _, err := t.tx.Exec(ctx, naiveReserveSQL, rt, dates, reserved); err != nil {
		return fmt.Errorf("naive reserve room type %d: %w", rt, mapErr(err))
	}
	return nil
}

func scanSlot(row pgx.CollectableRow) (domain.Slot, error) {
	var (
		sl domain.Slot
		t  time.Time
	)
	err := row.Scan(&sl.RoomTypeID, &t, &sl.TotalInventory, &sl.TotalReserved, &sl.Version)
	sl.Date = domain.DateFromTime(t)
	return sl, err
}
