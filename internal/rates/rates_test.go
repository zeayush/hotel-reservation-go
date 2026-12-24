package rates

import (
	"context"
	"errors"
	"testing"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

type fakeStore struct {
	from, to domain.Date // what NightlyPrices was asked for
	set      int64
}

func (f *fakeStore) RoomType(_ context.Context, id int64) (domain.RoomType, domain.Hotel, error) {
	if id != 1 {
		return domain.RoomType{}, domain.Hotel{}, domain.ErrNotFound
	}
	return domain.RoomType{ID: 1}, domain.Hotel{}, nil
}

func (f *fakeStore) SetRates(_ context.Context, _ int64, first, last domain.Date, _ int64) (int64, error) {
	f.set = int64(first.DaysUntil(last) + 1)
	return f.set, nil
}

func (f *fakeStore) NightlyPrices(_ context.Context, _ int64, from, to domain.Date) ([]domain.Rate, error) {
	f.from, f.to = from, to
	return nil, nil
}

func isValidation(err error, field string) bool {
	var ve *domain.ValidationError
	return errors.As(err, &ve) && ve.Field == field
}

func TestSetRates(t *testing.T) {
	t.Parallel()
	f := &fakeStore{}
	s := New(f)
	ctx := t.Context()
	d := domain.NewDate(2027, 1, 1)

	if n, err := s.SetRates(ctx, 1, d, d.AddDays(2), 900_000); err != nil || n != 3 {
		t.Errorf("SetRates = %d, %v", n, err)
	}
	if _, err := s.SetRates(ctx, 2, d, d, 1); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("missing room type: %v", err)
	}
	for _, tt := range []struct {
		name        string
		first, last domain.Date
		price       int64
		field       string
	}{
		{"missing dates", domain.Date{}, d, 1, "from"},
		{"reversed", d, d.AddDays(-1), 1, "to"},
		{"too long", d, d.AddDays(MaxRange), 1, "to"},
		{"negative", d, d, -1, "price_paise"},
	} {
		if _, err := s.SetRates(ctx, 1, tt.first, tt.last, tt.price); !isValidation(err, tt.field) {
			t.Errorf("%s: got %v, want a validation error on %s", tt.name, err, tt.field)
		}
	}
}

// Rates takes an inclusive range and asks the store for [first, last+1).
func TestRates_InclusiveRange(t *testing.T) {
	t.Parallel()
	f := &fakeStore{}
	d := domain.NewDate(2027, 1, 1)
	if _, err := New(f).Rates(t.Context(), 1, d, d.AddDays(2)); err != nil {
		t.Fatal(err)
	}
	if f.from != d || f.to != d.AddDays(3) {
		t.Errorf("asked the store for [%s, %s), want [%s, %s)", f.from, f.to, d, d.AddDays(3))
	}
}
