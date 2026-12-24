package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

// Rates are the book's room_type_rate (F7): a price per (room type, night). A
// night with no row costs the room type's base price.

// setRatesSQL writes one rate per night in [$3, $4] (inclusive), only for a live
// room type of a live hotel.
const setRatesSQL = `
INSERT INTO room_type_rates (hotel_id, room_type_id, stay_date, price_paise)
SELECT rt.hotel_id, rt.id, d::date, $2
  FROM room_types rt
  JOIN hotels h ON h.id = rt.hotel_id AND h.deleted_at IS NULL
 CROSS JOIN generate_series($3::date, $4::date, interval '1 day') AS d
 WHERE rt.id = $1 AND rt.deleted_at IS NULL
ON CONFLICT (room_type_id, stay_date) DO UPDATE
   SET price_paise = EXCLUDED.price_paise, updated_at = now()`

// SetRates sets the price of every night from first to last, inclusive, and
// returns how many nights it wrote. Existing reservations keep the price they
// were quoted. 0 means the room type is missing or deleted; the caller checks
// it exists first.
func (s *Store) SetRates(ctx context.Context, rt int64, first, last domain.Date, pricePaise int64) (int64, error) {
	tag, err := s.pool.Exec(ctx, setRatesSQL, rt, pricePaise, first.Time(), last.Time())
	if err != nil {
		return 0, fmt.Errorf("set rates of room type %d: %w", rt, mapErr(err))
	}
	return tag.RowsAffected(), nil
}

// nightlyPricesSQL returns one row per night in [$2, $3): the night's rate, or
// the base price. It is a primary-key range scan of room_type_rates.
const nightlyPricesSQL = `
SELECT d::date, COALESCE(r.price_paise, rt.price_paise)
  FROM room_types rt
 CROSS JOIN generate_series($2::date, $3::date - 1, interval '1 day') AS d
  LEFT JOIN room_type_rates r ON r.room_type_id = rt.id AND r.stay_date = d::date
 WHERE rt.id = $1
 ORDER BY d`

// NightlyPrices returns the price of each night of [from, to) for room type
// rt, in date order. A missing room type returns no nights; callers load it
// first.
func (s *Store) NightlyPrices(ctx context.Context, rt int64, from, to domain.Date) ([]domain.Rate, error) {
	rows, err := s.pool.Query(ctx, nightlyPricesSQL, rt, from.Time(), to.Time())
	if err != nil {
		return nil, fmt.Errorf("prices of room type %d: %w", rt, mapErr(err))
	}
	out, err := pgx.CollectRows(rows, scanRate)
	if err != nil {
		return nil, fmt.Errorf("prices of room type %d: %w", rt, mapErr(err))
	}
	return out, nil
}

// nightlyPricesForHotelSQL is nightlyPricesSQL for every live room type of a
// hotel, for availability.
const nightlyPricesForHotelSQL = `
SELECT rt.id, d::date, COALESCE(r.price_paise, rt.price_paise)
  FROM room_types rt
 CROSS JOIN generate_series($2::date, $3::date - 1, interval '1 day') AS d
  LEFT JOIN room_type_rates r ON r.room_type_id = rt.id AND r.stay_date = d::date
 WHERE rt.hotel_id = $1 AND rt.deleted_at IS NULL
 ORDER BY rt.id, d`

// NightlyPricesForHotel returns NightlyPrices for each live room type of the
// hotel, keyed by room type.
func (s *Store) NightlyPricesForHotel(ctx context.Context, hotelID int64, from, to domain.Date) (map[int64][]domain.Rate, error) {
	rows, err := s.pool.Query(ctx, nightlyPricesForHotelSQL, hotelID, from.Time(), to.Time())
	if err != nil {
		return nil, fmt.Errorf("prices of hotel %d: %w", hotelID, mapErr(err))
	}
	defer rows.Close()
	out := make(map[int64][]domain.Rate)
	for rows.Next() {
		var (
			rt int64
			d  time.Time
			r  domain.Rate
		)
		if err := rows.Scan(&rt, &d, &r.PricePaise); err != nil {
			return nil, fmt.Errorf("prices of hotel %d: %w", hotelID, mapErr(err))
		}
		r.Date = domain.DateFromTime(d)
		out[rt] = append(out[rt], r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("prices of hotel %d: %w", hotelID, mapErr(err))
	}
	return out, nil
}

func scanRate(row pgx.CollectableRow) (domain.Rate, error) {
	var (
		r domain.Rate
		d time.Time
	)
	err := row.Scan(&d, &r.PricePaise)
	r.Date = domain.DateFromTime(d)
	return r, err
}
