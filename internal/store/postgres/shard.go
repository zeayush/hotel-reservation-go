package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// Shard setup (IMPLEMENTATION_PLAN.md §9): on shard k of n, the hotels,
// room_types and rooms sequences yield only ids with id % n = k, so an id
// names its shard.

// shardedTables are the tables whose BIGSERIAL ids route. Their sequences
// have Postgres's default names.
var shardedTables = []struct{ table, seq string }{
	{"hotels", "hotels_id_seq"},
	{"room_types", "room_types_id_seq"},
	{"rooms", "rooms_id_seq"},
}

// ErrForeignIDs means a shard holds an id of another shard: it was used
// before `api shards init`, or with another N.
var ErrForeignIDs = errors.New("shard holds ids of another shard")

// ErrShardNotInitialized means the sequences don't step by N.
var ErrShardNotInitialized = errors.New("shard sequences not set up for this shard count")

// InitShard sets shard k of n's sequences: step n, next value the first id
// past every existing one with id % n = k (shard 0 starts at n: ids start at
// 1). It is idempotent, and refuses a shard holding another shard's ids.
func (s *Store) InitShard(ctx context.Context, k, n int) error {
	if n < 1 || k < 0 || k >= n {
		return fmt.Errorf("init shard %d of %d: bad shard", k, n)
	}
	return s.WithTx(ctx, func(tx *Tx) error {
		for _, t := range shardedTables {
			var maxID, foreign int64
			// The table name is a constant from shardedTables.
			q := fmt.Sprintf(`SELECT coalesce(max(id), 0), count(*) FILTER (WHERE id %% $1 <> $2) FROM %s`, t.table) //nolint:gosec // constant identifier
			if err := tx.tx.QueryRow(ctx, q, n, k).Scan(&maxID, &foreign); err != nil {
				return fmt.Errorf("init shard %d: read %s: %w", k, t.table, mapErr(err))
			}
			if foreign > 0 {
				return fmt.Errorf("init shard %d of %d: %s has %d: %w", k, n, t.table, foreign, ErrForeignIDs)
			}
			next := firstID(maxID, k, n)
			// ALTER SEQUENCE takes no parameters: constant name, integer values.
			alter := fmt.Sprintf(`ALTER SEQUENCE %s INCREMENT BY %d MINVALUE 1`, t.seq, n) //nolint:gosec // constant identifier, int
			if _, err := tx.tx.Exec(ctx, alter); err != nil {
				return fmt.Errorf("init shard %d: %s: %w", k, t.seq, mapErr(err))
			}
			if _, err := tx.tx.Exec(ctx, `SELECT setval($1::text::regclass, $2, false)`, t.seq, next); err != nil {
				return fmt.Errorf("init shard %d: %s: %w", k, t.seq, mapErr(err))
			}
		}
		return nil
	})
}

// firstID is the smallest id > maxID with id % n = k, at least 1.
func firstID(maxID int64, k, n int) int64 {
	n64, k64 := int64(n), int64(k)
	next := (maxID/n64)*n64 + k64
	for next <= maxID || next < 1 {
		next += n64
	}
	return next
}

const shardSequencesSQL = `
SELECT sequencename, increment_by FROM pg_sequences
 WHERE schemaname = 'public' AND sequencename = ANY($1)`

// CheckShard reports whether shard k of n is set up: every sequence steps
// by n and no row holds another shard's id. With n = 1 any setup passes.
func (s *Store) CheckShard(ctx context.Context, k, n int) error {
	if n <= 1 {
		return nil
	}
	names := make([]string, len(shardedTables))
	for i, t := range shardedTables {
		names[i] = t.seq
	}
	rows, err := s.pool.Query(ctx, shardSequencesSQL, names)
	if err != nil {
		return fmt.Errorf("check shard %d: %w", k, mapErr(err))
	}
	steps, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (int64, error) {
		var (
			name string
			inc  int64
		)
		err := row.Scan(&name, &inc)
		return inc, err
	})
	if err != nil {
		return fmt.Errorf("check shard %d: %w", k, mapErr(err))
	}
	if len(steps) != len(shardedTables) {
		return fmt.Errorf("check shard %d: found %d of %d sequences: %w", k, len(steps), len(shardedTables), ErrShardNotInitialized)
	}
	for _, inc := range steps {
		if inc != int64(n) {
			return fmt.Errorf("check shard %d of %d: a sequence steps by %d (run api shards init): %w", k, n, inc, ErrShardNotInitialized)
		}
	}
	for _, t := range shardedTables {
		var foreign int64
		q := fmt.Sprintf(`SELECT count(*) FROM %s WHERE id %% $1 <> $2`, t.table) //nolint:gosec // constant identifier
		if err := s.pool.QueryRow(ctx, q, n, k).Scan(&foreign); err != nil {
			return fmt.Errorf("check shard %d: %w", k, mapErr(err))
		}
		if foreign > 0 {
			return fmt.Errorf("check shard %d of %d: %s has %d: %w", k, n, t.table, foreign, ErrForeignIDs)
		}
	}
	return nil
}

// HotelCount is how many hotels the shard holds, deleted ones included: a
// new hotel goes to the shard with the fewest (§9).
func (s *Store) HotelCount(ctx context.Context) (int64, error) {
	var n int64
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM hotels`).Scan(&n); err != nil {
		return 0, fmt.Errorf("count hotels: %w", mapErr(err))
	}
	return n, nil
}
