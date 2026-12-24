package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

// held inserts r as a hold and reserves its two nights, as the hold path does.
func held(t *testing.T, s *Store, r domain.Reservation, ttl time.Duration) domain.Reservation {
	t.Helper()
	ctx := t.Context()
	if _, err := s.UpsertSlots(ctx, r.RoomTypeID, r.CheckIn, r.CheckOut.AddDays(-1), 2); err != nil {
		t.Fatal(err)
	}
	var got domain.Reservation
	err := s.WithTx(ctx, func(tx *Tx) error {
		var err error
		if got, _, err = tx.InsertReservation(ctx, r, ttl); err != nil {
			return err
		}
		slots, err := tx.ReadSlots(ctx, r.RoomTypeID, r.CheckIn, r.CheckOut)
		if err != nil {
			return err
		}
		dates, versions := []domain.Date{}, []int64{}
		for _, sl := range slots {
			dates, versions = append(dates, sl.Date), append(versions, sl.Version)
		}
		_, err = tx.ReserveSlots(ctx, r.RoomTypeID, dates, versions, r.Rooms)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func reservedOn(t *testing.T, s *Store, h domain.Hotel, from, to domain.Date) []int {
	t.Helper()
	slots, err := s.SlotsForHotel(t.Context(), h.ID, from, to)
	if err != nil {
		t.Fatal(err)
	}
	out := []int{}
	for _, sl := range slots {
		out = append(out, sl.TotalReserved)
	}
	return out
}

func TestLifecycle_PayCancelRefund(t *testing.T) {
	t.Parallel()
	s, _, h, rt := fixture(t)
	ctx := t.Context()
	r := held(t, s, newReservation(rt, "u_1", "k"), 10*time.Minute)

	got, err := s.SetPaymentOrder(ctx, r.ID, "fake", "order_fake_1")
	if err != nil || got.PaymentOrderID != "order_fake_1" || got.PaymentProvider != "fake" {
		t.Fatalf("set order = %+v, %v", got, err)
	}
	// Once only: a second order leaves the first.
	if got, _ := s.SetPaymentOrder(ctx, r.ID, "fake", "order_fake_2"); got.PaymentOrderID != "order_fake_1" {
		t.Errorf("second order replaced the first: %q", got.PaymentOrderID)
	}

	err = s.WithTx(ctx, func(tx *Tx) error {
		paid, ok, err := tx.MarkPaid(ctx, r.ID, "pay_1")
		if err != nil || !ok || paid.Status != domain.StatusPaid || paid.PaymentID != "pay_1" || paid.PaidAt.IsZero() {
			t.Errorf("mark paid = %+v, %v, %v", paid, ok, err)
		}
		if _, ok, _ := tx.MarkPaid(ctx, r.ID, "pay_2"); ok {
			t.Error("marked PAID twice")
		}
		refund := int64(600_000)
		c, ok, err := tx.Cancel(ctx, r.ID, domain.StatusPaid, domain.CancelGuest, &refund)
		if err != nil || !ok || c.Status != domain.StatusCanceled || c.RefundPaise != refund || c.CanceledAt.IsZero() {
			t.Errorf("cancel = %+v, %v, %v", c, ok, err)
		}
		n, err := tx.ReleaseSlots(ctx, rt.ID, r.CheckIn, r.CheckOut, r.Rooms)
		if err != nil || n != 2 {
			t.Errorf("release = %d, %v; want 2 nights", n, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := reservedOn(t, s, h, r.CheckIn, r.CheckOut); len(got) != 2 || got[0] != 0 || got[1] != 0 {
		t.Errorf("reserved after release = %v, want [0 0]", got)
	}

	// The refund is owed, but its first job try waits a minute.
	if due, err := s.ClaimDueRefunds(ctx, time.Now(), 10); err != nil || len(due) != 0 {
		t.Errorf("due now = %d, %v; want 0", len(due), err)
	}
	later := time.Now().Add(2 * time.Minute)
	due, err := s.ClaimDueRefunds(ctx, later, 10)
	if err != nil || len(due) != 1 || due[0].ID != r.ID {
		t.Fatalf("due in 2m = %v, %v", due, err)
	}
	// Claimed: the next try is a minute after the claim, so not due again yet.
	if again, _ := s.ClaimDueRefunds(ctx, later, 10); len(again) != 0 {
		t.Errorf("claimed twice at the same instant: %d", len(again))
	}
	if again, _ := s.ClaimDueRefunds(ctx, later.Add(61*time.Second), 10); len(again) != 1 {
		t.Errorf("after the 1m backoff: %d due, want 1", len(again))
	}

	err = s.WithTx(ctx, func(tx *Tx) error {
		ref, ok, err := tx.MarkRefunded(ctx, r.ID, "rfnd_1")
		if err != nil || !ok || ref.Status != domain.StatusRefunded || ref.RefundID != "rfnd_1" {
			t.Errorf("mark refunded = %+v, %v, %v", ref, ok, err)
		}
		if _, ok, _ := tx.MarkRefunded(ctx, r.ID, "rfnd_2"); ok {
			t.Error("refunded twice")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if due, _ := s.ClaimDueRefunds(ctx, later.Add(time.Hour), 10); len(due) != 0 {
		t.Errorf("a refunded reservation is still due: %d", len(due))
	}
}

func TestLifecycle_ExpireAndLatePayment(t *testing.T) {
	t.Parallel()
	s, _, _, rt := fixture(t)
	ctx := t.Context()
	r := held(t, s, newReservation(rt, "u_1", "k"), time.Second)

	claim := func(before time.Time) (domain.Reservation, bool) {
		var (
			got domain.Reservation
			ok  bool
		)
		err := s.WithTx(ctx, func(tx *Tx) error {
			var err error
			got, ok, err = tx.ClaimExpired(ctx, before)
			if err != nil || !ok {
				return err
			}
			_, _, err = tx.Cancel(ctx, got.ID, domain.StatusPending, domain.CancelPaymentTimeout, nil)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return got, ok
	}
	if _, ok := claim(time.Now().Add(-time.Minute)); ok {
		t.Fatal("claimed a hold that hasn't ended")
	}
	got, ok := claim(time.Now().Add(time.Minute))
	if !ok || got.ID != r.ID {
		t.Fatalf("claim = %v, %v", got.ID, ok)
	}
	if _, ok := claim(time.Now().Add(time.Minute)); ok {
		t.Error("claimed an expired hold twice")
	}

	err := s.WithTx(ctx, func(tx *Tx) error {
		late, ok, err := tx.RecordLatePayment(ctx, r.ID, "pay_late")
		if err != nil || !ok || late.PaymentID != "pay_late" || late.RefundPaise != late.AmountPaise || late.Status != domain.StatusCanceled {
			t.Errorf("late payment = %+v, %v, %v", late, ok, err)
		}
		if _, ok, _ := tx.RecordLatePayment(ctx, r.ID, "pay_other"); ok {
			t.Error("a second late payment was recorded")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if due, _ := s.ClaimDueRefunds(context.Background(), time.Now().Add(2*time.Minute), 10); len(due) != 1 {
		t.Errorf("the late payment's refund: %d due, want 1", len(due))
	}
}

func TestRoomTypeIncludingDeleted(t *testing.T) {
	t.Parallel()
	s, _, h, rt := fixture(t)
	ctx := t.Context()
	if err := s.DeleteHotel(ctx, h.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.RoomType(ctx, rt.ID); err == nil {
		t.Error("RoomType found a deleted room type")
	}
	got, hotel, err := s.RoomTypeIncludingDeleted(ctx, rt.ID)
	if err != nil || got.ID != rt.ID || hotel.ID != h.ID || string(got.RefundPolicy) == "" {
		t.Errorf("including deleted = %+v, %+v, %v", got, hotel, err)
	}
}
