package domain

import (
	"testing"
	"time"
)

func TestPercent_FloorsAndNeverOverRefunds(t *testing.T) {
	t.Parallel()
	tests := []struct {
		amount int64
		pct    int
		want   int64
	}{
		{1_200_000, 100, 1_200_000},
		{1_200_000, 50, 600_000},
		{999, 50, 499}, // 499.5 floors
		{1, 99, 0},
		{1_200_000, 0, 0},
	}
	for _, tt := range tests {
		if got := Percent(tt.amount, tt.pct); got != tt.want {
			t.Errorf("Percent(%d, %d) = %d, want %d", tt.amount, tt.pct, got, tt.want)
		}
		if got := Percent(tt.amount, tt.pct); got > tt.amount {
			t.Errorf("Percent(%d, %d) = %d exceeds the amount", tt.amount, tt.pct, got)
		}
	}
}

func TestStayPrice_SumsMixedRates(t *testing.T) {
	t.Parallel()
	nightly := []Rate{
		{Date: NewDate(2027, time.January, 1), PricePaise: 600_000}, // base
		{Date: NewDate(2027, time.January, 2), PricePaise: 900_000}, // a rate of its own
	}
	if got := StayPrice(nightly, 2); got != 3_000_000 {
		t.Errorf("got %d, want 3000000", got)
	}
	if got := StayPrice(nil, 1); got != 0 {
		t.Errorf("no nights: got %d, want 0", got)
	}
}

func TestReservationStatus_HoldsInventory(t *testing.T) {
	t.Parallel()
	want := map[ReservationStatus]bool{
		StatusPending:  true,
		StatusPaid:     true,
		StatusRejected: false,
		StatusCanceled: false,
		StatusRefunded: false,
	}
	for s, holds := range want {
		if got := s.HoldsInventory(); got != holds {
			t.Errorf("%s.HoldsInventory() = %v, want %v", s, got, holds)
		}
		if !s.Valid() {
			t.Errorf("%s.Valid() = false", s)
		}
	}
	if ReservationStatus("BOOKED").Valid() {
		t.Error("unknown status reported valid")
	}
}

func TestWaitlistStatus_Active(t *testing.T) {
	t.Parallel()
	for s, active := range map[WaitlistStatus]bool{
		WaitlistWaiting: true, WaitlistOffered: true,
		WaitlistFulfilled: false, WaitlistExpired: false, WaitlistCanceled: false,
	} {
		if s.Active() != active {
			t.Errorf("%s.Active() = %v, want %v", s, s.Active(), active)
		}
	}
}

func TestCapacity_Overbooking(t *testing.T) {
	t.Parallel()
	tests := []struct{ inventory, pct, want int }{
		{1, 10, 1}, // 1.1 rounds down: one room is still one room
		{10, 10, 11},
		{10, 0, 10},
		{9, 10, 9}, // 9.9
		{20, 15, 23},
		{0, 10, 0},
		{5, 100, 10},
	}
	for _, tt := range tests {
		if got := Capacity(tt.inventory, tt.pct); got != tt.want {
			t.Errorf("Capacity(%d, %d) = %d, want %d", tt.inventory, tt.pct, got, tt.want)
		}
		// The same bound as the reserved_bounds CHECK constraint.
		if tt.want*100 > tt.inventory*(100+tt.pct) || (tt.want+1)*100 <= tt.inventory*(100+tt.pct) {
			t.Errorf("Capacity(%d, %d) = %d disagrees with the CHECK constraint", tt.inventory, tt.pct, tt.want)
		}
	}
}

func TestSlot_Available(t *testing.T) {
	t.Parallel()
	if got := (Slot{TotalInventory: 5, TotalReserved: 3}).Available(); got != 2 {
		t.Errorf("got %d, want 2", got)
	}
	if got := (Slot{TotalInventory: 10, TotalReserved: 10, OverbookingPct: 10}).Available(); got != 1 {
		t.Errorf("with overbooking: got %d, want 1", got)
	}
}
