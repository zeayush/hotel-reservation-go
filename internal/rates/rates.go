// Package rates sets and reads the price of each night of a room type: the
// book's Rate service (F7). A night with no rate of its own costs the room
// type's base price. The booking package prices a stay from the same SQL when
// it places a hold, and the price is fixed from then on.
package rates

import (
	"context"
	"fmt"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

// MaxRange is the most nights one call may cover: the inventory window (730)
// plus one.
const MaxRange = 731

// Store is what the rates service needs from Postgres. *postgres.Store
// satisfies it.
type Store interface {
	RoomType(ctx context.Context, id int64) (domain.RoomType, domain.Hotel, error)
	SetRates(ctx context.Context, rt int64, first, last domain.Date, pricePaise int64) (int64, error)
	NightlyPrices(ctx context.Context, rt int64, from, to domain.Date) ([]domain.Rate, error)
}

// Service is the rates service.
type Service struct {
	store Store
}

// New returns a Service. It panics on a nil store: that is a wiring bug.
func New(s Store) *Service {
	if s == nil {
		panic("rates.New: nil store")
	}
	return &Service{store: s}
}

// SetRates sets the price of every night of room type rt from first to last,
// inclusive. Existing reservations keep the price they were quoted. A missing
// or deleted room type is domain.ErrNotFound.
func (s *Service) SetRates(ctx context.Context, rt int64, first, last domain.Date, pricePaise int64) (int64, error) {
	if err := checkRange(first, last); err != nil {
		return 0, err
	}
	if pricePaise < 0 {
		return 0, domain.Invalid("price_paise", "must not be negative")
	}
	if _, _, err := s.store.RoomType(ctx, rt); err != nil {
		return 0, fmt.Errorf("set rates: %w", err)
	}
	n, err := s.store.SetRates(ctx, rt, first, last, pricePaise)
	if err != nil {
		return 0, fmt.Errorf("set rates: %w", err)
	}
	return n, nil
}

// Rates returns the price of every night of room type rt from first to last,
// inclusive: its own rate, or the base price.
func (s *Service) Rates(ctx context.Context, rt int64, first, last domain.Date) ([]domain.Rate, error) {
	if err := checkRange(first, last); err != nil {
		return nil, err
	}
	if _, _, err := s.store.RoomType(ctx, rt); err != nil {
		return nil, fmt.Errorf("get rates: %w", err)
	}
	out, err := s.store.NightlyPrices(ctx, rt, first, last.AddDays(1))
	if err != nil {
		return nil, fmt.Errorf("get rates: %w", err)
	}
	return out, nil
}

func checkRange(first, last domain.Date) error {
	switch {
	case first.IsZero() || last.IsZero():
		return domain.Invalid("from", "from and to are required")
	case last.Before(first):
		return domain.Invalid("to", "must not be before from")
	case first.DaysUntil(last)+1 > MaxRange:
		return domain.Invalid("to", "at most %d nights per call, got %d", MaxRange, first.DaysUntil(last)+1)
	}
	return nil
}
