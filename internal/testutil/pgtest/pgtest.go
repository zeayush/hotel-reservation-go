// Package pgtest gives each test its own real, migrated Postgres database.
//
// One container per test package (started in TestMain via Main). Migrations run
// once, into a template database; each test then gets a fresh copy with
// CREATE DATABASE … TEMPLATE, so tests are isolated, can run in parallel and
// never truncate each other's tables.
//
// The package-level state below is test infrastructure owned by TestMain; it is
// the one exception to "no package-level mutable state".
package pgtest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/zeayush/hotel-reservation-go/internal/testutil"
	"github.com/zeayush/hotel-reservation-go/migrations"
)

// Image is the Postgres image tests run against; it matches deploy/docker-compose.yml.
const Image = "postgres:17"

const templateDB = "tmpl"

var (
	baseURL *url.URL      // container URL; Path is replaced per database
	admin   *pgxpool.Pool // connected to the "postgres" maintenance database
	// createMu serialises CREATE DATABASE … TEMPLATE: concurrent copies of one
	// template can fail with "source database is being accessed by other users".
	createMu sync.Mutex
)

// Main starts Postgres, runs the tests and removes the container. Call it from
// TestMain; a package that also needs Redis uses testutil.Main(m, pgtest.Start,
// redistest.Start) instead. Under -short it starts nothing.
func Main(m *testing.M) { testutil.Main(m, Start) }

// Start starts the container and migrates the template database, and returns
// the function that removes it. Under -short it starts nothing.
func Start() (stop func(), err error) {
	if testing.Short() {
		return func() {}, nil
	}
	ctx := context.Background()

	c, err := tcpostgres.Run(ctx, Image,
		tcpostgres.WithDatabase(templateDB),
		tcpostgres.WithUsername("test"),
		tcpostgres.WithPassword("test"),
		tcpostgres.BasicWaitStrategies(),
		// Parallel tests each hold a pool of up to 10; the default 100 is too
		// tight once the concurrency tests run beside the others.
		testcontainers.WithCmd("postgres", "-c", "max_connections=300", "-c", "fsync=off"),
	)
	if err != nil {
		return nil, fmt.Errorf("pgtest: start postgres: %w", err)
	}
	terminate := func() {
		if err := testcontainers.TerminateContainer(c); err != nil {
			fmt.Fprintf(os.Stderr, "pgtest: terminate postgres: %v\n", err)
		}
	}
	fail := func(err error) (func(), error) {
		terminate()
		return nil, fmt.Errorf("pgtest: %w", err)
	}

	raw, err := c.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		return fail(fmt.Errorf("connection string: %w", err))
	}
	if baseURL, err = url.Parse(raw); err != nil {
		return fail(fmt.Errorf("parse connection string: %w", err))
	}
	if err := migrateTemplate(ctx); err != nil {
		return fail(err)
	}
	if admin, err = pgxpool.New(ctx, dbURL("postgres")); err != nil {
		return fail(fmt.Errorf("connect admin: %w", err))
	}
	return func() {
		admin.Close()
		terminate()
	}, nil
}

// migrateTemplate applies the migrations to the template database, then closes
// every connection to it: CREATE DATABASE … TEMPLATE refuses a template with
// open connections.
func migrateTemplate(ctx context.Context) error {
	pool, err := pgxpool.New(ctx, dbURL(templateDB))
	if err != nil {
		return fmt.Errorf("connect template: %w", err)
	}
	defer pool.Close()
	db := stdlib.OpenDBFromPool(pool)
	defer db.Close()
	if _, err := migrations.Up(ctx, db); err != nil {
		return fmt.Errorf("migrate template: %w", err)
	}
	return nil
}

func dbURL(name string) string {
	u := *baseURL
	u.Path = "/" + name
	return u.String()
}

// Integration skips t under -short.
func Integration(t testing.TB) {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test: skipped under -short")
	}
}

// New returns a pool on a fresh database cloned from the migrated template. The
// database is dropped when the test ends. It skips t under -short.
func New(t testing.TB) *pgxpool.Pool {
	t.Helper()
	pool, _ := NewWithURL(t)
	return pool
}

// NewWithURL is New, and also returns the database's URL, for code under test
// that opens its own connections (migrations, cmd/racer).
func NewWithURL(t testing.TB) (*pgxpool.Pool, string) {
	t.Helper()
	Integration(t)
	if admin == nil {
		t.Fatal("pgtest: call pgtest.Main from TestMain")
	}
	ctx := context.Background()
	name := "t_" + randomHex(8)
	ident := pgx.Identifier{name}.Sanitize()

	createMu.Lock()
	_, err := admin.Exec(ctx, "CREATE DATABASE "+ident+" TEMPLATE "+templateDB)
	createMu.Unlock()
	if err != nil {
		t.Fatalf("pgtest: create database: %v", err)
	}

	u := dbURL(name)
	cfg, err := pgxpool.ParseConfig(u)
	if err != nil {
		t.Fatalf("pgtest: parse url: %v", err)
	}
	// The concurrency tests need more than a handful of connections; the
	// container allows 300 in total, shared by parallel tests.
	cfg.MaxConns = 10
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("pgtest: connect: %v", err)
	}
	t.Cleanup(func() {
		pool.Close()
		dropCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := admin.Exec(dropCtx, "DROP DATABASE IF EXISTS "+ident+" WITH (FORCE)"); err != nil {
			t.Errorf("pgtest: drop database: %v", err)
		}
	})
	return pool, u
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b) // crypto/rand.Read never fails (Go 1.24+)
	return hex.EncodeToString(b)
}
