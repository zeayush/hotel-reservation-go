package postgres

import (
	"context"
	"fmt"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

// archiveReservationsSQL moves up to $2 finished reservations whose stay ended
// before $1 to reservations_archive (F23), oldest first. Uses
// reservations_finished; SKIP LOCKED makes a second API process safe.
//
// What stays:
//   - PENDING and PAID: the invariant check counts them against their nights'
//     total_reserved, which is never reset;
//   - a refund still owed: the refunds job needs the row (N5);
//   - a message still queued: the reminders job re-reads the reservation (N7).
//
// Sent messages go with their reservation, and an ended waitlist entry keeps
// everything but the link to it. The foreign keys are checked once the whole
// statement is done, so the order of the parts doesn't matter. SELECT * relies
// on the two tables having the same columns: a migration that changes one must
// change the other.
const archiveReservationsSQL = `
WITH done AS (
  SELECT r.id
    FROM reservations r
   WHERE r.check_out < $1
     AND r.status IN ('REJECTED','CANCELED','REFUNDED')
     AND NOT (COALESCE(r.refund_paise, 0) > 0 AND r.refund_id IS NULL)
     AND NOT EXISTS (SELECT 1 FROM notifications n WHERE n.reservation_id = r.id AND n.status = 'PENDING')
   ORDER BY r.check_out
   LIMIT $2
     FOR UPDATE OF r SKIP LOCKED
), messages AS (
  DELETE FROM notifications WHERE reservation_id IN (SELECT id FROM done)
), offers AS (
  UPDATE waitlist_entries SET offered_reservation_id = NULL
   WHERE offered_reservation_id IN (SELECT id FROM done)
), moved AS (
  DELETE FROM reservations WHERE id IN (SELECT id FROM done) RETURNING *
)
INSERT INTO reservations_archive SELECT * FROM moved`

// ArchiveReservations moves up to limit finished reservations that checked out
// before before to the archive table, and returns how many it moved.
func (s *Store) ArchiveReservations(ctx context.Context, before domain.Date, limit int) (int, error) {
	tag, err := s.pool.Exec(ctx, archiveReservationsSQL, before.Time(), limit)
	if err != nil {
		return 0, fmt.Errorf("archive reservations: %w", mapErr(err))
	}
	return int(tag.RowsAffected()), nil
}
