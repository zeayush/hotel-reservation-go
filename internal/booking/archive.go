package booking

import (
	"context"
	"fmt"
	"time"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

// ArchiveFinished is the archive job (F23, §7): reservations that ended
// REJECTED, CANCELED or REFUNDED, and whose stay was over ARCHIVE_AFTER ago,
// move to reservations_archive. The API no longer finds them there. It returns
// how many it moved.
func (s *Service) ArchiveFinished(ctx context.Context) (int, error) {
	// A UTC date: a day either way doesn't matter this long after the stay.
	before := domain.DateOf(s.clock.Now().Add(-s.cfg.ArchiveAfter), time.UTC)
	total := 0
	for {
		n, err := s.store.ArchiveReservations(ctx, before, archiveBatch)
		total += n
		if err != nil {
			return total, fmt.Errorf("archive finished: %w", err)
		}
		if n < archiveBatch {
			return total, nil
		}
	}
}
