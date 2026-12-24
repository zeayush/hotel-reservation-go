package domain

import "testing"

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

func TestStayPrice(t *testing.T) {
	t.Parallel()
	if got := StayPrice(600_000, 2, 1); got != 1_200_000 {
		t.Errorf("got %d, want 1200000", got)
	}
}

func TestReservationStatus_HoldsInventory(t *testing.T) {
	t.Parallel()
	want := map[ReservationStatus]bool{
		StatusPendingPayment: true,
		StatusConfirmed:      true,
		StatusCancelled:      false,
		StatusExpired:        false,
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

func TestWaitlistAndRefundStatus_Active(t *testing.T) {
	t.Parallel()
	for s, active := range map[WaitlistStatus]bool{
		WaitlistWaiting: true, WaitlistOffered: true,
		WaitlistFulfilled: false, WaitlistExpired: false, WaitlistCancelled: false,
	} {
		if s.Active() != active {
			t.Errorf("%s.Active() = %v, want %v", s, s.Active(), active)
		}
	}
	for s, active := range map[RefundStatus]bool{
		RefundPending: true, RefundSubmitting: true, RefundProcessing: true,
		RefundSucceeded: false, RefundFailed: false,
	} {
		if s.Active() != active {
			t.Errorf("%s.Active() = %v, want %v", s, s.Active(), active)
		}
	}
}

func TestSlot_Available(t *testing.T) {
	t.Parallel()
	if got := (Slot{TotalInventory: 5, TotalReserved: 3}).Available(); got != 2 {
		t.Errorf("got %d, want 2", got)
	}
}
