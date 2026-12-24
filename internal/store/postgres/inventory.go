package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

// Capacity is total_inventory × (100 + overbooking_pct) / 100, rounded down
// (domain.Capacity). Every bound below is written as
//
//	reserved * 100 <= total_inventory * (100 + overbooking_pct)
//
// the same integer form as the reserved_bounds CHECK, so the query and the
// constraint can never disagree by a rounding step.

const slotColumns = `ri.hotel_id, ri.room_type_id, ri.stay_date, ri.total_inventory, ri.total_reserved, ri.overbooking_pct, ri.version`

// upsertSlotsSQL creates or resizes one slot per night in [$2, $3] (inclusive),
// copying the hotel's id and overbooking onto each row (F6). A night where the
// rooms already reserved would exceed the new capacity is skipped: the DO
// UPDATE's WHERE is false, so the row is neither changed nor returned. Resizing
// bumps the version, so a booker that read the old row conflicts instead of
// writing over the change. A missing or deleted room type writes nothing.
const upsertSlotsSQL = `
INSERT INTO room_inventory AS ri (hotel_id, room_type_id, stay_date, total_inventory, overbooking_pct)
SELECT rt.hotel_id, rt.id, d::date, $4, h.overbooking_pct
  FROM room_types rt
  JOIN hotels h ON h.id = rt.hotel_id AND h.deleted_at IS NULL
 CROSS JOIN generate_series($2::date, $3::date, interval '1 day') AS d
 WHERE rt.id = $1 AND rt.deleted_at IS NULL
ON CONFLICT (room_type_id, stay_date) DO UPDATE
   SET total_inventory = EXCLUDED.total_inventory,
       overbooking_pct = EXCLUDED.overbooking_pct,
       version         = ri.version + 1,
       updated_at      = now()
 WHERE ri.total_reserved * 100 <= EXCLUDED.total_inventory * (100 + EXCLUDED.overbooking_pct)
RETURNING ri.stay_date`

// UpsertSlots creates or resizes the slots of room type rt for every night from
// first to last, inclusive, and returns the nights it wrote. Nights it didn't
// return were skipped because more rooms are reserved than the new capacity.
// The caller checks the room type exists: a missing one writes nothing.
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

// patchSlotSQL sets one night's total, unless the rooms already reserved would
// exceed the new capacity. It returns the previous total, so the caller knows
// whether inventory grew (and the waitlist should run). The CTE's FOR UPDATE
// makes the read and the write one step.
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
   AND ri.total_reserved * 100 <= $3 * (100 + ri.overbooking_pct)
RETURNING prev.total_inventory`

const slotExistsSQL = `
SELECT true FROM room_inventory WHERE room_type_id = $1 AND stay_date = $2`

// PatchSlot sets the total inventory of one night and returns the previous
// total. A night with no slot is domain.ErrNotFound; a total whose capacity is
// below the rooms already reserved is domain.ErrBelowReserved.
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

// slotsForHotelSQL uses room_inventory_hotel (hotel_id, stay_date). The join
// drops the slots of deleted room types.
const slotsForHotelSQL = `
SELECT ` + slotColumns + `
  FROM room_inventory ri
  JOIN room_types rt ON rt.id = ri.room_type_id AND rt.deleted_at IS NULL
 WHERE ri.hotel_id = $1
   AND ri.stay_date >= $2 AND ri.stay_date < $3
 ORDER BY ri.room_type_id, ri.stay_date`

// SlotsForHotel returns the slots of every live room type of the hotel for the
// nights [checkIn, checkOut), ordered by room type and date. Nights with no
// slot are absent. It reads committed rows without locking: availability is a
// snapshot, and the hold path re-checks.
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
// UPDATE, on purpose: the book rejects pessimistic locking, and a row lock here
// would make the version column pointless.
const readSlotsSQL = `
SELECT ` + slotColumns + `
  FROM room_inventory ri
 WHERE ri.room_type_id = $1 AND ri.stay_date >= $2 AND ri.stay_date < $3
 ORDER BY ri.stay_date`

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

// reserveSlotsSQL is the version check (F12, §6.1 step 5). Each night matches
// only if its version is still the one read and the rooms still fit within its
// capacity. Under READ COMMITTED, a writer that blocked on another's row lock
// re-evaluates this WHERE against the committed row, so the second of two
// racing writers matches nothing. The unnest arrays pair element by element:
// build both from one sorted slice.
const reserveSlotsSQL = `
UPDATE room_inventory ri
   SET total_reserved = ri.total_reserved + $3, version = ri.version + 1, updated_at = now()
  FROM unnest($2::date[], $4::bigint[]) AS u(stay_date, expected_version)
 WHERE ri.room_type_id = $1 AND ri.stay_date = u.stay_date
   AND ri.version = u.expected_version
   AND (ri.total_reserved + $3) * 100 <= ri.total_inventory * (100 + ri.overbooking_pct)`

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

// fillWindowSQL creates the slots the inventory window is missing (F3): for
// every live room type with at least one available room, a slot per night
// from the hotel's today ($1 in its timezone) for $2 nights, sized to the room
// count and carrying the hotel's overbooking. Existing slots are left alone,
// so an admin's resize or maintenance patch survives.
const fillWindowSQL = `
INSERT INTO room_inventory (hotel_id, room_type_id, stay_date, total_inventory, overbooking_pct)
SELECT rt.hotel_id, rt.id, d::date, rc.n, h.overbooking_pct
  FROM room_types rt
  JOIN hotels h ON h.id = rt.hotel_id AND h.deleted_at IS NULL
  JOIN LATERAL (
         SELECT count(*)::int AS n
           FROM rooms r
          WHERE r.room_type_id = rt.id AND r.deleted_at IS NULL AND r.is_available
       ) rc ON rc.n > 0
 CROSS JOIN LATERAL generate_series(
         ($1::timestamptz AT TIME ZONE h.timezone)::date,
         ($1::timestamptz AT TIME ZONE h.timezone)::date + ($2::int - 1),
         interval '1 day') AS d
 WHERE rt.deleted_at IS NULL
ON CONFLICT (room_type_id, stay_date) DO NOTHING`

// FillWindow creates the missing slots of every hotel for the days nights
// starting at each hotel's today (now, in its timezone), and returns how many
// it created.
func (s *Store) FillWindow(ctx context.Context, now time.Time, days int) (int64, error) {
	tag, err := s.pool.Exec(ctx, fillWindowSQL, now, days)
	if err != nil {
		return 0, fmt.Errorf("fill inventory window: %w", mapErr(err))
	}
	return tag.RowsAffected(), nil
}

func scanSlot(row pgx.CollectableRow) (domain.Slot, error) {
	var (
		sl domain.Slot
		t  time.Time
	)
	err := row.Scan(&sl.HotelID, &sl.RoomTypeID, &t, &sl.TotalInventory, &sl.TotalReserved, &sl.OverbookingPct, &sl.Version)
	sl.Date = domain.DateFromTime(t)
	return sl, err
}
