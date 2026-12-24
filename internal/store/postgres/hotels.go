package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

// Deleted hotels, room types and rooms stay in their tables with deleted_at set
// (soft delete, F8). Every read here filters them out, so to the rest of the
// system they don't exist; reservations that point at them are unchanged.

func toPGTime(t domain.TimeOfDay) pgtype.Time {
	us := (int64(t.Hour)*60 + int64(t.Minute)) * int64(time.Minute/time.Microsecond)
	return pgtype.Time{Microseconds: us, Valid: true}
}

func fromPGTime(t pgtype.Time) domain.TimeOfDay {
	minutes := t.Microseconds / int64(time.Minute/time.Microsecond)
	return domain.TimeOfDay{Hour: int(minutes / 60), Minute: int(minutes % 60)}
}

// ---- hotels -----------------------------------------------------------------

const hotelColumns = `id, name, timezone, checkin_time, overbooking_pct, created_at, updated_at`

const createHotelSQL = `
INSERT INTO hotels (name, timezone, checkin_time, overbooking_pct)
VALUES ($1, $2, $3, $4)
RETURNING ` + hotelColumns

// CreateHotel inserts h and returns the stored row.
func (s *Store) CreateHotel(ctx context.Context, h domain.Hotel) (domain.Hotel, error) {
	got, err := scanHotel(s.pool.QueryRow(ctx, createHotelSQL,
		h.Name, h.Timezone, toPGTime(h.CheckinTime), h.OverbookingPct))
	if err != nil {
		return domain.Hotel{}, fmt.Errorf("create hotel: %w", mapErr(err))
	}
	return got, nil
}

const hotelSQL = `SELECT ` + hotelColumns + ` FROM hotels WHERE id = $1 AND deleted_at IS NULL`

// Hotel returns hotel id, or domain.ErrNotFound if it doesn't exist or was
// deleted.
func (s *Store) Hotel(ctx context.Context, id int64) (domain.Hotel, error) {
	h, err := scanHotel(s.pool.QueryRow(ctx, hotelSQL, id))
	if err != nil {
		return domain.Hotel{}, fmt.Errorf("hotel %d: %w", id, mapErr(err))
	}
	return h, nil
}

const hotelsSQL = `SELECT ` + hotelColumns + ` FROM hotels WHERE deleted_at IS NULL ORDER BY id`

// Hotels returns every hotel that isn't deleted, oldest first.
func (s *Store) Hotels(ctx context.Context) ([]domain.Hotel, error) {
	rows, err := s.pool.Query(ctx, hotelsSQL)
	if err != nil {
		return nil, fmt.Errorf("hotels: %w", mapErr(err))
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.Hotel, error) {
		return scanHotel(row)
	})
	if err != nil {
		return nil, fmt.Errorf("hotels: %w", mapErr(err))
	}
	return out, nil
}

const updateHotelSQL = `
UPDATE hotels
   SET name = $2, timezone = $3, checkin_time = $4, overbooking_pct = $5, updated_at = now()
 WHERE id = $1 AND deleted_at IS NULL
RETURNING ` + hotelColumns

// updateFutureOverbookingSQL copies the hotel's overbooking onto its slots from
// $3 on (F6). Past nights keep the value they were sold under. A night already
// holding more than the new capacity fails reserved_bounds, and with it the
// whole update. It uses room_inventory_hotel.
const updateFutureOverbookingSQL = `
UPDATE room_inventory
   SET overbooking_pct = $2, version = version + 1, updated_at = now()
 WHERE hotel_id = $1 AND stay_date >= $3 AND overbooking_pct <> $2`

// UpdateHotel replaces the hotel's editable fields and, in the same
// transaction, gives its slots from today on the new overbooking. today is the
// hotel's date, in its (new) timezone. A night that already holds more
// reservations than the new capacity allows is domain.ErrBelowReserved and
// nothing changes. A missing or deleted hotel is domain.ErrNotFound.
func (s *Store) UpdateHotel(ctx context.Context, h domain.Hotel, today domain.Date) (domain.Hotel, error) {
	var got domain.Hotel
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var err error
		got, err = scanHotel(tx.QueryRow(ctx, updateHotelSQL,
			h.ID, h.Name, h.Timezone, toPGTime(h.CheckinTime), h.OverbookingPct))
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, updateFutureOverbookingSQL, h.ID, h.OverbookingPct, today.Time())
		return err
	})
	switch {
	case isCheckViolation(err, "reserved_bounds"):
		return domain.Hotel{}, fmt.Errorf("hotel %d overbooking %d%%: %w", h.ID, h.OverbookingPct, domain.ErrBelowReserved)
	case err != nil:
		return domain.Hotel{}, fmt.Errorf("update hotel %d: %w", h.ID, mapErr(err))
	}
	return got, nil
}

const deleteHotelSQL = `
UPDATE hotels SET deleted_at = now(), updated_at = now() WHERE id = $1 AND deleted_at IS NULL`

// DeleteHotel soft-deletes the hotel. Its room types, rooms and slots vanish
// with it, because every read joins the hotel. domain.ErrNotFound if it doesn't
// exist or was already deleted.
func (s *Store) DeleteHotel(ctx context.Context, id int64) error {
	return s.softDelete(ctx, deleteHotelSQL, "hotel", id)
}

func scanHotel(row scanner) (domain.Hotel, error) {
	var (
		h  domain.Hotel
		ci pgtype.Time
	)
	err := row.Scan(&h.ID, &h.Name, &h.Timezone, &ci, &h.OverbookingPct, &h.CreatedAt, &h.UpdatedAt)
	h.CheckinTime = fromPGTime(ci)
	return h, err
}

// ---- room types -------------------------------------------------------------

const roomTypeColumns = `rt.id, rt.hotel_id, rt.name, rt.price_paise, rt.refund_policy, rt.created_at, rt.updated_at`

// createRoomTypeSQL inserts only under a live hotel: no row returned means the
// hotel is missing or deleted.
const createRoomTypeSQL = `
INSERT INTO room_types AS rt (hotel_id, name, price_paise, refund_policy)
SELECT h.id, $2, $3, $4::jsonb FROM hotels h WHERE h.id = $1 AND h.deleted_at IS NULL
RETURNING ` + roomTypeColumns

// CreateRoomType inserts rt. A missing or deleted hotel is domain.ErrNotFound.
func (s *Store) CreateRoomType(ctx context.Context, rt domain.RoomType) (domain.RoomType, error) {
	got, err := scanRoomType(s.pool.QueryRow(ctx, createRoomTypeSQL,
		rt.HotelID, rt.Name, rt.PricePaise, string(rt.RefundPolicy)))
	if err != nil {
		return domain.RoomType{}, fmt.Errorf("create room type in hotel %d: %w", rt.HotelID, mapErr(err))
	}
	return got, nil
}

// roomTypeSQL loads a room type with its hotel: price, policy, timezone,
// check-in time and overbooking, everything the hold and cancel paths need, in
// one join.
const roomTypeSQL = `
SELECT ` + roomTypeColumns + `,
       h.id, h.name, h.timezone, h.checkin_time, h.overbooking_pct, h.created_at, h.updated_at
  FROM room_types rt
  JOIN hotels h ON h.id = rt.hotel_id AND h.deleted_at IS NULL
 WHERE rt.id = $1 AND rt.deleted_at IS NULL`

// roomTypeIncludingDeletedSQL is roomTypeSQL without the soft-delete filters:
// a reservation made before a delete is still valid (§6.7), and cancelling it
// needs its policy and check-in time.
const roomTypeIncludingDeletedSQL = `
SELECT ` + roomTypeColumns + `,
       h.id, h.name, h.timezone, h.checkin_time, h.overbooking_pct, h.created_at, h.updated_at
  FROM room_types rt
  JOIN hotels h ON h.id = rt.hotel_id
 WHERE rt.id = $1`

// RoomType returns room type id and its hotel, or domain.ErrNotFound if either
// is missing or deleted.
func (s *Store) RoomType(ctx context.Context, id int64) (domain.RoomType, domain.Hotel, error) {
	return s.roomType(ctx, roomTypeSQL, id)
}

// RoomTypeIncludingDeleted is RoomType for a room type or hotel that may have
// been deleted since a reservation was made.
func (s *Store) RoomTypeIncludingDeleted(ctx context.Context, id int64) (domain.RoomType, domain.Hotel, error) {
	return s.roomType(ctx, roomTypeIncludingDeletedSQL, id)
}

func (s *Store) roomType(ctx context.Context, sql string, id int64) (domain.RoomType, domain.Hotel, error) {
	var (
		rt     domain.RoomType
		h      domain.Hotel
		policy []byte
		ci     pgtype.Time
	)
	err := s.pool.QueryRow(ctx, sql, id).Scan(
		&rt.ID, &rt.HotelID, &rt.Name, &rt.PricePaise, &policy, &rt.CreatedAt, &rt.UpdatedAt,
		&h.ID, &h.Name, &h.Timezone, &ci, &h.OverbookingPct, &h.CreatedAt, &h.UpdatedAt,
	)
	if err != nil {
		return domain.RoomType{}, domain.Hotel{}, fmt.Errorf("room type %d: %w", id, mapErr(err))
	}
	rt.RefundPolicy = json.RawMessage(policy)
	h.CheckinTime = fromPGTime(ci)
	return rt, h, nil
}

// roomTypesForHotelSQL uses room_types_hotel.
const roomTypesForHotelSQL = `
SELECT ` + roomTypeColumns + `
  FROM room_types rt
 WHERE rt.hotel_id = $1 AND rt.deleted_at IS NULL
 ORDER BY rt.id`

// RoomTypesForHotel returns the hotel's room types that aren't deleted, oldest
// first.
func (s *Store) RoomTypesForHotel(ctx context.Context, hotelID int64) ([]domain.RoomType, error) {
	rows, err := s.pool.Query(ctx, roomTypesForHotelSQL, hotelID)
	if err != nil {
		return nil, fmt.Errorf("room types of hotel %d: %w", hotelID, mapErr(err))
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.RoomType, error) {
		return scanRoomType(row)
	})
	if err != nil {
		return nil, fmt.Errorf("room types of hotel %d: %w", hotelID, mapErr(err))
	}
	return out, nil
}

const updateRoomTypeSQL = `
UPDATE room_types AS rt
   SET name = $2, price_paise = $3, refund_policy = $4::jsonb, updated_at = now()
  FROM hotels h
 WHERE rt.id = $1 AND rt.deleted_at IS NULL
   AND h.id = rt.hotel_id AND h.deleted_at IS NULL
RETURNING ` + roomTypeColumns

// UpdateRoomType replaces the room type's name, base price and refund policy.
// Existing reservations keep the price they were quoted. domain.ErrNotFound if
// the room type or its hotel is missing or deleted.
func (s *Store) UpdateRoomType(ctx context.Context, rt domain.RoomType) (domain.RoomType, error) {
	got, err := scanRoomType(s.pool.QueryRow(ctx, updateRoomTypeSQL,
		rt.ID, rt.Name, rt.PricePaise, string(rt.RefundPolicy)))
	if err != nil {
		return domain.RoomType{}, fmt.Errorf("update room type %d: %w", rt.ID, mapErr(err))
	}
	return got, nil
}

const deleteRoomTypeSQL = `
UPDATE room_types SET deleted_at = now(), updated_at = now() WHERE id = $1 AND deleted_at IS NULL`

// DeleteRoomType soft-deletes the room type. domain.ErrNotFound if it doesn't
// exist or was already deleted.
func (s *Store) DeleteRoomType(ctx context.Context, id int64) error {
	return s.softDelete(ctx, deleteRoomTypeSQL, "room type", id)
}

func scanRoomType(row scanner) (domain.RoomType, error) {
	var (
		rt     domain.RoomType
		policy []byte
	)
	err := row.Scan(&rt.ID, &rt.HotelID, &rt.Name, &rt.PricePaise, &policy, &rt.CreatedAt, &rt.UpdatedAt)
	rt.RefundPolicy = json.RawMessage(policy)
	return rt, err
}

// softDelete runs a "SET deleted_at" statement on one row. No row changed is
// domain.ErrNotFound.
func (s *Store) softDelete(ctx context.Context, sql, what string, id int64) error {
	tag, err := s.pool.Exec(ctx, sql, id)
	switch {
	case err != nil:
		return fmt.Errorf("delete %s %d: %w", what, id, mapErr(err))
	case tag.RowsAffected() == 0:
		return fmt.Errorf("%s %d: %w", what, id, domain.ErrNotFound)
	}
	return nil
}
