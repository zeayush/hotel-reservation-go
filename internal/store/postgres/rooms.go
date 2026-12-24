package postgres

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

// Rooms are the book's room table (F8). No reservation points at one: rooms are
// assigned at check-in. Their count per room type seeds the slots the
// inventory window job creates.

const roomColumns = `r.id, r.hotel_id, r.room_type_id, r.number, r.floor, r.is_available, r.created_at, r.updated_at`

// createRoomSQL inserts only if the room type is live and belongs to the
// (live) hotel: no row returned means one of them is missing, deleted, or
// mismatched. A duplicate number in the hotel is rooms_number → ErrConflict.
const createRoomSQL = `
INSERT INTO rooms AS r (hotel_id, room_type_id, number, floor, is_available)
SELECT rt.hotel_id, rt.id, $3, $4, $5
  FROM room_types rt
  JOIN hotels h ON h.id = rt.hotel_id AND h.deleted_at IS NULL
 WHERE rt.id = $2 AND rt.hotel_id = $1 AND rt.deleted_at IS NULL
RETURNING ` + roomColumns

// CreateRoom inserts r. A room type that is missing, deleted, or in another
// hotel is domain.ErrNotFound; a number already used in the hotel is
// domain.ErrConflict.
func (s *Store) CreateRoom(ctx context.Context, r domain.Room) (domain.Room, error) {
	got, err := scanRoom(s.pool.QueryRow(ctx, createRoomSQL, r.HotelID, r.RoomTypeID, r.Number, r.Floor, r.Available))
	if err != nil {
		return domain.Room{}, fmt.Errorf("create room in hotel %d: %w", r.HotelID, mapErr(err))
	}
	return got, nil
}

const roomSQL = `
SELECT ` + roomColumns + `
  FROM rooms r
  JOIN hotels h ON h.id = r.hotel_id AND h.deleted_at IS NULL
 WHERE r.id = $1 AND r.deleted_at IS NULL`

// Room returns room id, or domain.ErrNotFound if it or its hotel is missing or
// deleted.
func (s *Store) Room(ctx context.Context, id int64) (domain.Room, error) {
	r, err := scanRoom(s.pool.QueryRow(ctx, roomSQL, id))
	if err != nil {
		return domain.Room{}, fmt.Errorf("room %d: %w", id, mapErr(err))
	}
	return r, nil
}

// roomsForHotelSQL uses rooms_number (hotel_id, number).
const roomsForHotelSQL = `
SELECT ` + roomColumns + `
  FROM rooms r
 WHERE r.hotel_id = $1 AND r.deleted_at IS NULL
 ORDER BY r.number`

// RoomsForHotel returns the hotel's rooms that aren't deleted, by number.
func (s *Store) RoomsForHotel(ctx context.Context, hotelID int64) ([]domain.Room, error) {
	rows, err := s.pool.Query(ctx, roomsForHotelSQL, hotelID)
	if err != nil {
		return nil, fmt.Errorf("rooms of hotel %d: %w", hotelID, mapErr(err))
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.Room, error) {
		return scanRoom(row)
	})
	if err != nil {
		return nil, fmt.Errorf("rooms of hotel %d: %w", hotelID, mapErr(err))
	}
	return out, nil
}

// updateRoomSQL moves the room to another room type only within its hotel, and
// only to a live one.
const updateRoomSQL = `
UPDATE rooms AS r
   SET room_type_id = $2, number = $3, floor = $4, is_available = $5, updated_at = now()
  FROM room_types rt, hotels h
 WHERE r.id = $1 AND r.deleted_at IS NULL
   AND rt.id = $2 AND rt.hotel_id = r.hotel_id AND rt.deleted_at IS NULL
   AND h.id = r.hotel_id AND h.deleted_at IS NULL
RETURNING ` + roomColumns

// UpdateRoom replaces the room's type, number, floor and availability. It
// doesn't touch existing slots (§6.7): the window job counts rooms only for
// nights it creates. domain.ErrNotFound if the room, its hotel, or the new room
// type (in the same hotel) is missing or deleted; a duplicate number is
// domain.ErrConflict.
func (s *Store) UpdateRoom(ctx context.Context, r domain.Room) (domain.Room, error) {
	got, err := scanRoom(s.pool.QueryRow(ctx, updateRoomSQL, r.ID, r.RoomTypeID, r.Number, r.Floor, r.Available))
	if err != nil {
		return domain.Room{}, fmt.Errorf("update room %d: %w", r.ID, mapErr(err))
	}
	return got, nil
}

const deleteRoomSQL = `
UPDATE rooms SET deleted_at = now(), updated_at = now() WHERE id = $1 AND deleted_at IS NULL`

// DeleteRoom soft-deletes the room. Its number becomes free for a new room.
func (s *Store) DeleteRoom(ctx context.Context, id int64) error {
	return s.softDelete(ctx, deleteRoomSQL, "room", id)
}

func scanRoom(row scanner) (domain.Room, error) {
	var r domain.Room
	err := row.Scan(&r.ID, &r.HotelID, &r.RoomTypeID, &r.Number, &r.Floor, &r.Available, &r.CreatedAt, &r.UpdatedAt)
	return r, err
}
