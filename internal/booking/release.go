package booking

import (
	"context"
	"errors"
	"fmt"
	"time"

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

// promoteTimeout bounds the promoter run after a release. It runs detached
// from the request: the guest who freed the rooms has their answer either way,
// and the waitlist job is the safety net (§6.6).
const promoteTimeout = 10 * time.Second

// released runs after a transaction that freed r's rooms has committed: the
// waitlist promoter, wired in main (OnRelease).
func (s *Service) released(ctx context.Context, r domain.Reservation) {
	if s.onRelease == nil {
		return
	}
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), promoteTimeout)
	defer cancel()
	s.onRelease(pctx, r)
}
