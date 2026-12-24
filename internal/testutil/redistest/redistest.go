// Package redistest gives each test its own empty Redis logical database.
//
// One container per test package (started in TestMain via Main). Its 16 logical
// databases are leased to tests through a buffered channel acting as a
// semaphore, so up to 16 parallel tests get isolation without a container each.
package redistest

import (
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/redis/go-redis/v9"
	"github.com/testcontainers/testcontainers-go"
	tcredis "github.com/testcontainers/testcontainers-go/modules/redis"

	"github.com/zeayush/hotel-reservation-go/internal/testutil"
)

// Image is the Redis image tests run against; it matches deploy/docker-compose.yml.
const Image = "redis:7.4"

const logicalDBs = 16

var (
	base *redis.Options
	dbs  chan int // free logical DB indices
)

// Main starts Redis, runs the tests and removes the container. Call it from
// TestMain. Under -short it starts nothing.
func Main(m *testing.M) { testutil.Main(m, Start) }

// Start starts the container and returns the function that removes it. Under
// -short it starts nothing.
func Start() (stop func(), err error) {
	if testing.Short() {
		return func() {}, nil
	}
	ctx := context.Background()
	c, err := tcredis.Run(ctx, Image)
	if err != nil {
		return nil, fmt.Errorf("redistest: start redis: %w", err)
	}
	terminate := func() {
		if err := testcontainers.TerminateContainer(c); err != nil {
			fmt.Fprintf(os.Stderr, "redistest: terminate redis: %v\n", err)
		}
	}
	url, err := c.ConnectionString(ctx)
	if err != nil {
		terminate()
		return nil, fmt.Errorf("redistest: connection string: %w", err)
	}
	if base, err = redis.ParseURL(url); err != nil {
		terminate()
		return nil, fmt.Errorf("redistest: parse url: %w", err)
	}
	dbs = make(chan int, logicalDBs)
	for i := range logicalDBs {
		dbs <- i
	}
	return terminate, nil
}

// New returns a client on a leased, empty logical database. It blocks while all
// 16 are in use, and flushes and returns the database when the test ends. It
// skips t under -short.
func New(t testing.TB) *redis.Client {
	t.Helper()
	if testing.Short() {
		t.Skip("integration test: skipped under -short")
	}
	if dbs == nil {
		t.Fatal("redistest: call redistest.Main from TestMain")
	}
	db := <-dbs
	opt := *base
	opt.DB = db
	client := redis.NewClient(&opt)
	if err := client.FlushDB(context.Background()).Err(); err != nil {
		dbs <- db
		t.Fatalf("redistest: flush db %d: %v", db, err)
	}
	t.Cleanup(func() {
		if err := client.FlushDB(context.Background()).Err(); err != nil {
			t.Errorf("redistest: flush db %d: %v", db, err)
		}
		_ = client.Close()
		dbs <- db
	})
	return client
}
