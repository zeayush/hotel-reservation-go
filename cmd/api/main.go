// Command api serves the hotel reservation REST API.
//
//	api                     serve HTTP (HTTP_ADDR)
//	api migrate up|down|status
//	api healthcheck         GET /healthz on this host; exit 0 if 200 (distroless
//	                        has no curl, so compose healthchecks run this)
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"
	_ "time/tzdata" // hotel timezones must load in a distroless image

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/redis/go-redis/v9"

	"github.com/zeayush/hotel-reservation-go/internal/booking"
	"github.com/zeayush/hotel-reservation-go/internal/config"
	"github.com/zeayush/hotel-reservation-go/internal/httpapi"
	"github.com/zeayush/hotel-reservation-go/internal/inventory"
	"github.com/zeayush/hotel-reservation-go/internal/lock"
	"github.com/zeayush/hotel-reservation-go/internal/platform/clock"
	"github.com/zeayush/hotel-reservation-go/internal/platform/ids"
	"github.com/zeayush/hotel-reservation-go/internal/platform/logging"
	"github.com/zeayush/hotel-reservation-go/internal/store/postgres"
	"github.com/zeayush/hotel-reservation-go/migrations"
)

// version is set at build time (-X main.version=...).
var version = "dev"

// Exit codes.
const (
	exitOK     = 0
	exitFailed = 1
	exitUsage  = 2
)

const usage = `usage:
  api                          serve HTTP
  api migrate up|down|status   manage the schema
  api healthcheck              probe /healthz on this host`

func main() { os.Exit(run(os.Args[1:])) }

func run(args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// healthcheck needs only HTTP_ADDR, and must work even if the rest of the
	// configuration would fail to load.
	if len(args) > 0 && args[0] == "healthcheck" {
		return healthcheck(ctx, os.Getenv("HTTP_ADDR"))
	}

	cfg, err := config.Load(os.Getenv)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return exitUsage
	}
	log := logging.New(os.Stderr, cfg.LogFormat, cfg.LogLevel).
		With(slog.String(logging.KeyReplica, cfg.Replica))

	switch {
	case len(args) == 0:
		err = serve(ctx, cfg, log)
	case args[0] == "migrate" && len(args) == 2:
		err = migrate(ctx, cfg, log, args[1])
	default:
		fmt.Fprintln(os.Stderr, usage)
		return exitUsage
	}
	if err != nil {
		log.Error("exiting", logging.Err(err))
		return exitFailed
	}
	return exitOK
}

func serve(ctx context.Context, cfg config.Config, log *slog.Logger) error {
	log.Info("starting api", slog.String("version", version))

	pool, err := openPool(ctx, cfg.PG, true)
	if err != nil {
		return err
	}
	defer pool.Close()

	rdb, err := openRedis(ctx, cfg.Redis, log)
	if err != nil {
		return err
	}
	defer func() { _ = rdb.Close() }()

	reg := prometheus.NewRegistry()
	reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)

	clk := clock.Real{}
	store := postgres.New(pool)

	breaker := lock.NewBreaker(clk, 0, 0)
	reg.MustRegister(lock.BreakerCollector(breaker))
	locker := lock.NewRedis(rdb, breaker, clk, lock.NewMetrics(reg))

	bcfg, err := bookingConfig(cfg.Booking, cfg.DevEndpoints)
	if err != nil {
		return err
	}
	log.Info("booking strategy", slog.String(logging.KeyStrategy, string(bcfg.Strategy)),
		slog.Bool("lock_tx_guard", bcfg.LockTxGuard), slog.Bool("dev_endpoints", cfg.DevEndpoints))
	if bcfg.Strategy == booking.StrategyNaive {
		log.Warn("BOOKING_STRATEGY=naive: double bookings are expected (demo only)")
	}

	// TODO(payment/provider.go, Day 4): the payment provider, into booking.
	bookings := booking.New(booking.Deps{
		Store:   bookingStore{store},
		Locker:  locker,
		Clock:   clk,
		IDs:     ids.V7{},
		Config:  bcfg,
		Metrics: booking.NewMetrics(reg),
		Log:     log,
	})

	srv := httpapi.New(httpapi.Deps{
		Log:          log,
		Registry:     reg,
		Clock:        clk,
		IDs:          ids.V7{},
		Inventory:    inventory.New(store),
		Booking:      bookings,
		PingPostgres: store.Ping,
		PingRedis: func(ctx context.Context) error {
			// Degraded while the lock breaker isn't closed, even if a ping
			// would get through: bookings are on the fallback path.
			if s := breaker.State(); s != lock.Closed {
				return fmt.Errorf("lock breaker %s", s)
			}
			return rdb.Ping(ctx).Err()
		},
		AdminKey:       cfg.AdminAPIKey.Reveal(),
		Replica:        cfg.Replica,
		RequestTimeout: cfg.RequestTimeout,
		DevEndpoints:   cfg.DevEndpoints,
	})
	return srv.Run(ctx, cfg.HTTPAddr, cfg.ShutdownDrain)
}

// bookingStore adapts *postgres.Store to booking.Store. Go can't pass a
// func(booking.Tx) where func(*postgres.Tx) is expected, so WithTx is wrapped;
// every other method is promoted.
type bookingStore struct{ *postgres.Store }

func (s bookingStore) WithTx(ctx context.Context, fn func(booking.Tx) error) error {
	return s.Store.WithTx(ctx, func(tx *postgres.Tx) error { return fn(tx) })
}

func bookingConfig(c config.BookingConfig, dev bool) (booking.Config, error) {
	strategy, err := booking.ParseStrategy(c.Strategy)
	if err != nil {
		return booking.Config{}, err
	}
	return booking.Config{
		Strategy:             strategy,
		NaiveDelay:           c.NaiveDelay,
		Chaos:                dev,
		LockTTL:              c.LockTTL,
		LockWait:             c.LockWait,
		LockTxGuard:          c.LockTxGuard,
		HoldTTL:              c.HoldTTL,
		OptimisticMaxRetries: c.OptimisticMaxRetries,
	}, nil
}

// openPool connects to Postgres and pings it. withStatementTimeout sets the
// server-side statement_timeout on every connection; migrations run without
// it, since a future index build may legitimately take longer.
func openPool(ctx context.Context, c config.PGConfig, withStatementTimeout bool) (*pgxpool.Pool, error) {
	pc, err := pgxpool.ParseConfig(c.URL.Reveal())
	if err != nil {
		// pgx redacts the password in parse errors.
		return nil, fmt.Errorf("parse DATABASE_URL: %w", err)
	}
	pc.MaxConns = c.MaxConns
	if withStatementTimeout && c.StatementTimeout > 0 {
		pc.ConnConfig.RuntimeParams["statement_timeout"] = strconv.FormatInt(c.StatementTimeout.Milliseconds(), 10)
	}
	pool, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		return nil, fmt.Errorf("create postgres pool: %w", err)
	}
	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := pool.Ping(pctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("connect to postgres: %w", err)
	}
	return pool, nil
}

// openRedis builds the client with PLAN.md §4's short timeouts, so a dead Redis
// sends bookings to the fallback within about 200ms instead of hanging them.
// An unreachable Redis at start is a warning, not an error: the API serves
// degraded (PLAN.md §5) and go-redis reconnects on its own.
func openRedis(ctx context.Context, c config.RedisConfig, log *slog.Logger) (*redis.Client, error) {
	opt, err := redis.ParseURL(c.URL.Reveal())
	if err != nil {
		return nil, errors.New("parse REDIS_URL: want redis://[user:pass@]host:port/db")
	}
	opt.DialTimeout = 200 * time.Millisecond
	opt.ReadTimeout = 100 * time.Millisecond
	opt.WriteTimeout = 100 * time.Millisecond
	opt.PoolTimeout = 200 * time.Millisecond
	rdb := redis.NewClient(opt)

	pctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err := rdb.Ping(pctx).Err(); err != nil {
		log.Warn("redis unreachable at start; serving degraded", logging.Err(err))
	}
	return rdb, nil
}

func migrate(ctx context.Context, cfg config.Config, log *slog.Logger, cmd string) error {
	pool, err := openPool(ctx, cfg.PG, false)
	if err != nil {
		return err
	}
	defer pool.Close()
	db := stdlib.OpenDBFromPool(pool)
	defer func() { _ = db.Close() }()

	switch cmd {
	case "up":
		v, err := migrations.Up(ctx, db)
		if err != nil {
			return err
		}
		log.Info("schema up to date", slog.Int64("version", v))
	case "down":
		v, err := migrations.Version(ctx, db)
		if err != nil {
			return err
		}
		if v == 0 {
			log.Info("schema already empty")
			return nil
		}
		// One migration back. Versions are dense (00001, 00002, ...).
		if err := migrations.DownTo(ctx, db, v-1); err != nil {
			return err
		}
		log.Info("rolled back", slog.Int64("from", v), slog.Int64("to", v-1))
	case "status":
		v, err := migrations.Version(ctx, db)
		if err != nil {
			return err
		}
		fmt.Println(v)
	default:
		return fmt.Errorf("migrate: unknown command %q (want up, down or status)", cmd)
	}
	return nil
}

// healthcheck GETs /healthz on the local listener and returns 0 on 200.
func healthcheck(ctx context.Context, addr string) int {
	if addr == "" {
		addr = ":8080"
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "healthcheck: bad HTTP_ADDR:", err)
		return exitFailed
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	url := "http://" + net.JoinHostPort(host, port) + "/healthz"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, "healthcheck:", err)
		return exitFailed
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		fmt.Fprintln(os.Stderr, "healthcheck:", err)
		return exitFailed
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintln(os.Stderr, "healthcheck: status", resp.StatusCode)
		return exitFailed
	}
	return exitOK
}
