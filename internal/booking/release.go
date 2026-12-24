package booking

import (
	"context"
	"errors"
	"fmt"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

// errNoChange: a conditional update matched nothing because another writer
// moved the reservation first. The transaction is rolled back and the caller
// re-reads.
var errNoChange = errors.New("booking: reservation changed concurrently")

// releaseTx gives r's rooms back, in the transaction that moved it out of
// PENDING or PAID (§6.4). It takes no Redis lock: a booker holding the lock on
// one of these nights sees a version conflict and finishes optimistically.
func releaseTx(ctx context.Context, tx Tx, r domain.Reservation) error {
	n, err := tx.ReleaseSlots(ctx, r.RoomTypeID, r.CheckIn, r.CheckOut, r.Rooms)
	if err != nil {
		return err
	}
	if want := int64(r.CheckIn.DaysUntil(r.CheckOut)); n != want {
		// The hold reserved every night, and slots are never deleted: a
		// mismatch is a bug. Roll back rather than release part of a stay.
		return fmt.Errorf("release %s: %d of %d nights", r.ID, n, want)
	}
	return nil
}

// released runs after a transaction that freed r's rooms has committed.
//
// TODO(waitlist, Day 6): run the promoter for r's room type and nights (§6.6).
func (s *Service) released(_ context.Context, _ domain.Reservation) {}
