// Package postgres holds every SQL statement in the system.
//
// Each statement is a const next to the one method that runs it, with a comment
// naming the index it relies on. Services never import this package: they
// declare the small interfaces they need in their own ports.go, and cmd/*
// passes *Store in. Driver errors are translated into domain errors in one place
// (errors.go); nothing outside this package sees pgx or pgconn errors.
package postgres

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Store runs queries against the pool.
type Store struct {
	pool *pgxpool.Pool
}

// New returns a Store. It panics on a nil pool: that is a wiring bug.
func New(pool *pgxpool.Pool) *Store {
	if pool == nil {
		panic("postgres.New: nil pool")
	}
	return &Store{pool: pool}
}

// Tx exposes the store methods that must run inside a caller-controlled
// transaction (the hold path, confirm, cancel, the reaper). Services see it
// only through their own port interfaces.
type Tx struct {
	tx pgx.Tx
}

// WithTx runs fn in a READ COMMITTED transaction, committing if fn returns nil
// and rolling back otherwise. Domain errors from fn pass through untouched;
// driver errors from begin or commit are translated.
func (s *Store) WithTx(ctx context.Context, fn func(*Tx) error) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		return fn(&Tx{tx: tx})
	})
	if err != nil {
		return fmt.Errorf("transaction: %w", mapErr(err))
	}
	return nil
}

// Ping checks that Postgres answers.
func (s *Store) Ping(ctx context.Context) error {
	if err := s.pool.Ping(ctx); err != nil {
		return fmt.Errorf("ping: %w", mapErr(err))
	}
	return nil
}
