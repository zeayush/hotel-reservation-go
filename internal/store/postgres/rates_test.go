package postgres

import (
	"encoding/json"
	"testing"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

// F7: a night's rate overrides the base price; other nights cost the base.
func TestRates(t *testing.T) {
	t.Parallel()
	s, _, h, rt := fixture(t) // base 600_000
	ctx := t.Context()
	first := domain.NewDate(2027, 1, 1)

	n, err := s.SetRates(ctx, rt.ID, first.AddDays(1), first.AddDays(2), 900_000)
	if err != nil || n != 2 {
		t.Fatalf("SetRates = %d, %v", n, err)
	}
	// Setting again overwrites.
	if n, err := s.SetRates(ctx, rt.ID, first.AddDays(2), first.AddDays(2), 800_000); err != nil || n != 1 {
		t.Fatalf("SetRates again = %d, %v", n, err)
	}

	got, err := s.NightlyPrices(ctx, rt.ID, first, first.AddDays(4))
	if err != nil {
		t.Fatal(err)
	}
	want := []int64{600_000, 900_000, 800_000, 600_000}
	if len(got) != len(want) {
		t.Fatalf("prices = %+v", got)
	}
	for i, w := range want {
		if got[i].Date != first.AddDays(i) || got[i].PricePaise != w {
			t.Errorf("night %d = %+v, want %s at %d", i, got[i], first.AddDays(i), w)
		}
	}
	if domain.StayPrice(got, 2) != 2*(600_000+900_000+800_000+600_000) {
		t.Errorf("stay price = %d", domain.StayPrice(got, 2))
	}

	// The hotel-wide read has the same nights for every live room type.
	plain, err := s.CreateRoomType(ctx, domain.RoomType{HotelID: h.ID, Name: "Plain", PricePaise: 100, RefundPolicy: json.RawMessage(`{"name":"full"}`)})
	if err != nil {
		t.Fatal(err)
	}
	all, err := s.NightlyPricesForHotel(ctx, h.ID, first, first.AddDays(4))
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 || len(all[rt.ID]) != 4 || all[rt.ID][1].PricePaise != 900_000 || all[plain.ID][1].PricePaise != 100 {
		t.Errorf("NightlyPricesForHotel = %+v", all)
	}

	// A missing room type writes nothing.
	if n, err := s.SetRates(ctx, 999_999, first, first, 1); err != nil || n != 0 {
		t.Errorf("SetRates for a missing room type = %d, %v", n, err)
	}
}
