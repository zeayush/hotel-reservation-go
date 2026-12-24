package migrations_test

import (
	"testing"

	"github.com/jackc/pgx/v5/stdlib"

	"github.com/zeayush/hotel-reservation-go/internal/testutil/pgtest"
	"github.com/zeayush/hotel-reservation-go/migrations"
)

func TestMain(m *testing.M) { pgtest.Main(m) }

// The Down section is run once here, so it isn't dead code the day someone
// needs it (IMPLEMENTATION_PLAN.md, migrations entry).
func TestDownThenUp(t *testing.T) {
	pool := pgtest.New(t) // already migrated (cloned from the template)
	db := stdlib.OpenDBFromPool(pool)
	defer db.Close()
	ctx := t.Context()

	if err := migrations.DownTo(ctx, db, 0); err != nil {
		t.Fatalf("down: %v", err)
	}
	if v, err := migrations.Version(ctx, db); err != nil || v != 0 {
		t.Fatalf("version after down = %d, %v; want 0", v, err)
	}
	v, err := migrations.Up(ctx, db)
	if err != nil {
		t.Fatalf("up again: %v", err)
	}
	if v < 1 {
		t.Errorf("version after up = %d", v)
	}
}
