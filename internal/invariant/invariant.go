// Package invariant runs scripts/invariant_check.sql from Go, for the
// concurrency tests and cmd/racer, so tests and demos judge correctness with
// the one query psql runs too.
package invariant

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// psqlOnlyMarker separates the view (run from Go) from the psql-only report.
const psqlOnlyMarker = "-- @psql-only"

// Violation is one room-night whose counter disagrees with its reservations,
// or whose reservations exceed its capacity.
type Violation struct {
	RoomTypeID     int64
	StayDate       time.Time
	TotalInventory int
	OverbookingPct int
	TotalReserved  int // what room_inventory says
	ActualReserved int // what the live reservations add up to
}

func (v Violation) String() string {
	return fmt.Sprintf("room type %d, %s: inventory %d (+%d%%), reserved %d, actually held %d",
		v.RoomTypeID, v.StayDate.Format(time.DateOnly), v.TotalInventory, v.OverbookingPct, v.TotalReserved, v.ActualReserved)
}

// Load reads the check from path and returns the statement that creates the
// invariant_violations view.
func Load(path string) (string, error) {
	b, err := os.ReadFile(path) //nolint:gosec // a repo file named by the caller
	if err != nil {
		return "", fmt.Errorf("read invariant check: %w", err)
	}
	view, _, ok := strings.Cut(string(b), psqlOnlyMarker)
	if !ok {
		return "", fmt.Errorf("invariant check %s: no %q marker", path, psqlOnlyMarker)
	}
	view = strings.TrimSpace(view)
	if !strings.Contains(view, "invariant_violations") {
		return "", errors.New("invariant check: the part before the marker must create invariant_violations")
	}
	return view, nil
}

// Check runs viewSQL (from Load) and returns every violation. The view is
// temporary, so both statements run on one connection.
func Check(ctx context.Context, pool *pgxpool.Pool, viewSQL string) ([]Violation, error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, fmt.Errorf("invariant check: %w", err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, viewSQL); err != nil {
		return nil, fmt.Errorf("invariant check: create view: %w", err)
	}
	rows, err := conn.Query(ctx, `
SELECT room_type_id, stay_date, total_inventory, overbooking_pct, total_reserved, actual_reserved
  FROM invariant_violations ORDER BY room_type_id, stay_date`)
	if err != nil {
		return nil, fmt.Errorf("invariant check: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Violation, error) {
		var v Violation
		err := row.Scan(&v.RoomTypeID, &v.StayDate, &v.TotalInventory, &v.OverbookingPct, &v.TotalReserved, &v.ActualReserved)
		return v, err
	})
	if err != nil {
		return nil, fmt.Errorf("invariant check: %w", err)
	}
	return out, nil
}
