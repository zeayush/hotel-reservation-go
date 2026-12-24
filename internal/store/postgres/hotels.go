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

func toPGTime(t domain.TimeOfDay) pgtype.Time {
	us := (int64(t.Hour)*60 + int64(t.Minute)) * int64(time.Minute/time.Microsecond)
	return pgtype.Time{Microseconds: us, Valid: true}
}

func fromPGTime(t pgtype.Time) domain.TimeOfDay {
	minutes := t.Microseconds / int64(time.Minute/time.Microsecond)
	return domain.TimeOfDay{Hour: int(minutes / 60), Minute: int(minutes % 60)}
}

const createHotelSQL = `
INSERT INTO hotels (name, timezone, checkin_time)
VALUES ($1, $2, $3)
RETURNING id, created_at`

// CreateHotel inserts h and returns it with its ID and creation time.
func (s *Store) CreateHotel(ctx context.Context, h domain.Hotel) (domain.Hotel, error) {
	err := s.pool.QueryRow(ctx, createHotelSQL, h.Name, h.Timezone, toPGTime(h.CheckinTime)).
		Scan(&h.ID, &h.CreatedAt)
	if err != nil {
		return domain.Hotel{}, fmt.Errorf("create hotel: %w", mapErr(err))
	}
	return h, nil
}

const hotelSQL = `
SELECT id, name, timezone, checkin_time, created_at
  FROM hotels
 WHERE id = $1`

// Hotel returns hotel id, or domain.ErrNotFound.
func (s *Store) Hotel(ctx context.Context, id int64) (domain.Hotel, error) {
	var (
		h  domain.Hotel
		ci pgtype.Time
	)
	err := s.pool.QueryRow(ctx, hotelSQL, id).Scan(&h.ID, &h.Name, &h.Timezone, &ci, &h.CreatedAt)
	if err != nil {
		return domain.Hotel{}, fmt.Errorf("hotel %d: %w", id, mapErr(err))
	}
	h.CheckinTime = fromPGTime(ci)
	return h, nil
}

const createRoomTypeSQL = `
INSERT INTO room_types (hotel_id, name, price_paise, refund_policy)
VALUES ($1, $2, $3, $4::jsonb)
RETURNING id, created_at`

// CreateRoomType inserts rt. A missing hotel is domain.ErrNotFound (the foreign
// key).
func (s *Store) CreateRoomType(ctx context.Context, rt domain.RoomType) (domain.RoomType, error) {
	err := s.pool.QueryRow(ctx, createRoomTypeSQL, rt.HotelID, rt.Name, rt.PricePaise, string(rt.RefundPolicy)).
		Scan(&rt.ID, &rt.CreatedAt)
	if err != nil {
		return domain.RoomType{}, fmt.Errorf("create room type: %w", mapErr(err))
	}
	return rt, nil
}

// roomTypeSQL loads a room type with its hotel: price, policy, timezone and
// check-in time, everything the hold and cancel paths need, in one join.
const roomTypeSQL = `
SELECT rt.id, rt.hotel_id, rt.name, rt.price_paise, rt.refund_policy, rt.created_at,
       h.id, h.name, h.timezone, h.checkin_time, h.created_at
  FROM room_types rt
  JOIN hotels h ON h.id = rt.hotel_id
 WHERE rt.id = $1`

// RoomType returns room type id and its hotel, or domain.ErrNotFound.
func (s *Store) RoomType(ctx context.Context, id int64) (domain.RoomType, domain.Hotel, error) {
	var (
		rt     domain.RoomType
		h      domain.Hotel
		policy []byte
		ci     pgtype.Time
	)
	err := s.pool.QueryRow(ctx, roomTypeSQL, id).Scan(
		&rt.ID, &rt.HotelID, &rt.Name, &rt.PricePaise, &policy, &rt.CreatedAt,
		&h.ID, &h.Name, &h.Timezone, &ci, &h.CreatedAt,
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
SELECT id, hotel_id, name, price_paise, refund_policy, created_at
  FROM room_types
 WHERE hotel_id = $1
 ORDER BY id`

// RoomTypesForHotel returns the hotel's room types, oldest first.
func (s *Store) RoomTypesForHotel(ctx context.Context, hotelID int64) ([]domain.RoomType, error) {
	rows, err := s.pool.Query(ctx, roomTypesForHotelSQL, hotelID)
	if err != nil {
		return nil, fmt.Errorf("room types of hotel %d: %w", hotelID, mapErr(err))
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.RoomType, error) {
		var (
			rt     domain.RoomType
			policy []byte
		)
		err := row.Scan(&rt.ID, &rt.HotelID, &rt.Name, &rt.PricePaise, &policy, &rt.CreatedAt)
		rt.RefundPolicy = json.RawMessage(policy)
		return rt, err
	})
	if err != nil {
		return nil, fmt.Errorf("room types of hotel %d: %w", hotelID, mapErr(err))
	}
	return out, nil
}
