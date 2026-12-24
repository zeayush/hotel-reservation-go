// Command api serves the hotel reservation REST API.
//
//	api                     serve HTTP (HTTP_ADDR) and run the background jobs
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
	"sync"
	"syscall"
	"time"
	_ "time/tzdata" // hotel timezones must load in a distroless image

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/redis/go-redis/v9"

	"github.com/zeayush/hotel-reservation-go/internal/booking"
	"github.com/zeayush/hotel-reservation-go/internal/cache"
	"github.com/zeayush/hotel-reservation-go/internal/catalog"
	"github.com/zeayush/hotel-reservation-go/internal/config"
	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/httpapi"
	"github.com/zeayush/hotel-reservation-go/internal/inventory"
	"github.com/zeayush/hotel-reservation-go/internal/lock"
	"github.com/zeayush/hotel-reservation-go/internal/notify"
	"github.com/zeayush/hotel-reservation-go/internal/payment"
	"github.com/zeayush/hotel-reservation-go/internal/platform/clock"
	"github.com/zeayush/hotel-reservation-go/internal/platform/ids"
	"github.com/zeayush/hotel-reservation-go/internal/platform/logging"
	"github.com/zeayush/hotel-reservation-go/internal/platform/run"
	"github.com/zeayush/hotel-reservation-go/internal/rates"
	"github.com/zeayush/hotel-reservation-go/internal/refund"
	"github.com/zeayush/hotel-reservation-go/internal/reminders"
	"github.com/zeayush/hotel-reservation-go/internal/store/postgres"
	"github.com/zeayush/hotel-reservation-go/internal/waitlist"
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
	log := logging.New(os.Stderr, cfg.LogFormat, cfg.LogLevel)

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

// Job intervals (§7).
const (
	expiryEvery          = 15 * time.Second
	refundsEvery         = time.Minute
	inventoryWindowEvery = time.Hour
	remindersEvery       = 5 * time.Second
	waitlistEvery        = time.Minute
)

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

	notifier, err := newNotifier(cfg.Notify, log)
	if err != nil {
		return err
	}

	clk := clock.Real{}
	store := postgres.New(pool)

	// booking and the waitlist need each other: a release runs the promoter,
	// and the promoter holds through booking. wl is set before any request or
	// job can release rooms.
	var wl *waitlist.Service
	invOpts := []inventory.Option{
		inventory.WithOnGrow(func(ctx context.Context, rt int64, from, to domain.Date) {
			if _, err := wl.Promote(ctx, rt, from, to); err != nil {
				log.WarnContext(ctx, "promoter after slot grew failed; the waitlist job will retry", logging.Err(err))
			}
		}),
	}
	var slotCache *cache.Cache
	if cfg.Cache.Enabled {
		slotCache = cache.New(rdb, cfg.Cache.TTL)
		invOpts = append(invOpts, inventory.WithCache(slotCache, log))
	} else {
		log.Info("inventory cache disabled (CACHE_ENABLED=false): availability reads Postgres")
	}
	inv := inventory.New(store, clk, cfg.InventoryWindowDays, invOpts...)

	// The fake is the only provider (§6.2): in memory, lost on restart.
	payments := payment.NewFake()
	policies := refund.DefaultRegistry()
	bookings := booking.New(booking.Deps{
		Store:    bookingStore{store},
		Locker:   lock.NewRedis(rdb, clk),
		Payments: payments,
		Policies: policies,
		Clock:    clk,
		IDs:      ids.V7{},
		Config: booking.Config{
			LockTTL:              cfg.Booking.LockTTL,
			LockWait:             cfg.Booking.LockWait,
			HoldTTL:              cfg.Booking.HoldTTL,
			HoldGrace:            cfg.Booking.HoldGrace,
			OptimisticMaxRetries: cfg.Booking.OptimisticMaxRetries,
			PublicURL:            cfg.Notify.PublicURL,
			CheckinReminderLead:  cfg.Notify.CheckinReminderLead,
			HoldReminderLead:     cfg.Notify.HoldReminderLead,
		},
		Log:       log,
		OnRelease: func(ctx context.Context, r domain.Reservation) { wl.AfterRelease(ctx, r) },
	})
	wl = waitlist.New(waitlist.Deps{
		Store:    waitlistStore{store},
		Booking:  bookings,
		Clock:    clk,
		IDs:      ids.V7{},
		OfferTTL: cfg.Waitlist.OfferTTL,
		Log:      log,
	})
	sender := reminders.New(store, notifier, clk, log)

	var fakeCheckout httpapi.FakeCheckoutFunc
	if cfg.DevEndpoints {
		fakeCheckout = payments.Checkout
		log.Warn("dev endpoints enabled: POST /v1/dev/fake-checkout/{order_id}")
	}
	srv := httpapi.New(httpapi.Deps{
		Log:            log,
		Clock:          clk,
		IDs:            ids.V7{},
		Catalog:        catalog.New(store, clk, policies),
		Rates:          rates.New(store),
		Inventory:      inv,
		Booking:        bookings,
		Waitlist:       wl,
		PingPostgres:   store.Ping,
		PingRedis:      func(ctx context.Context) error { return rdb.Ping(ctx).Err() },
		FakeCheckout:   fakeCheckout,
		AdminKey:       cfg.AdminAPIKey.Reveal(),
		RequestTimeout: cfg.RequestTimeout,
	})

	// The background jobs (§7) live as long as the server. They stop when it
	// has drained, so nothing they do races the shutdown of the pool.
	jobCtx, stopJobs := context.WithCancel(context.WithoutCancel(ctx))
	var jobs sync.WaitGroup
	defer func() {
		stopJobs()
		jobs.Wait()
	}()
	every := func(name string, interval time.Duration, fn func(context.Context) error) {
		jobs.Go(func() { _ = run.Every(jobCtx, name, interval, log, fn) })
	}
	every("expiry", expiryEvery, func(ctx context.Context) error {
		_, err := bookings.ExpireHolds(ctx) // each expiry is logged
		return err
	})
	every("refunds", refundsEvery, func(ctx context.Context) error {
		n, err := bookings.RetryRefunds(ctx)
		if n > 0 {
			log.Info("owed refunds settled", slog.Int("count", n))
		}
		return err
	})
	every("inventory_window", inventoryWindowEvery, func(ctx context.Context) error {
		n, err := inv.FillWindow(ctx)
		if n > 0 {
			log.Info("inventory window filled", slog.Int64("slots", n), slog.Int("days", cfg.InventoryWindowDays))
		}
		return err
	})
	if slotCache != nil {
		name := consumerName()
		consumer := cache.NewConsumer(rdb, slotCache, cfg.Cache.Stream, cfg.Cache.Group, name, log)
		log.Info("cdc consumer starting", slog.String("stream", cfg.Cache.Stream),
			slog.String("group", cfg.Cache.Group), slog.String("consumer", name))
		jobs.Go(func() { _ = consumer.Run(jobCtx) })
	}
	every("reminders", remindersEvery, func(ctx context.Context) error {
		res, err := sender.Run(ctx)
		if res != (reminders.Result{}) {
			log.Info("notifications", slog.Int("sent", res.Sent), slog.Int("skipped", res.Skipped),
				slog.Int("failed", res.Failed), slog.Int("retrying", res.Retrying))
		}
		return err
	})
	every("waitlist", waitlistEvery, func(ctx context.Context) error {
		n, err := wl.PromoteAll(ctx)
		if n > 0 {
			log.Info("waitlist offers made", slog.Int("count", n))
		}
		return err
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

// waitlistStore adapts *postgres.Store to waitlist.Store, as bookingStore does.
type waitlistStore struct{ *postgres.Store }

func (s waitlistStore) WithTx(ctx context.Context, fn func(waitlist.Tx) error) error {
	return s.Store.WithTx(ctx, func(tx *postgres.Tx) error { return fn(tx) })
}

// consumerName names this process in the CDC consumer group: the host, so a
// restart picks up its own unacknowledged entries.
func consumerName() string {
	host, err := os.Hostname()
	if err != nil || host == "" {
		return "api-" + strconv.Itoa(os.Getpid())
	}
	return host
}

// newNotifier picks NOTIFIER's notify.Notifier.
func newNotifier(c config.NotifyConfig, log *slog.Logger) (notify.Notifier, error) {
	if c.Notifier != config.NotifierHTTP {
		log.Info("notifications go to the log (NOTIFIER=log)")
		return notify.NewLog(log), nil
	}
	n, err := notify.NewHTTP(c.BaseURL, c.APIKey.Reveal())
	if err != nil {
		return nil, fmt.Errorf("notifier: %w", err)
	}
	log.Info("notifications go to notification-system-go", slog.String("base_url", c.BaseURL))
	return n, nil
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

// openRedis builds the client with §5.2's short timeouts (200ms dial, 100ms
// read), so a dead Redis sends bookings to the optimistic fallback quickly
// instead of hanging them. An unreachable Redis at start is a warning, not an
// error: the API serves degraded and go-redis reconnects on its own.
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
		addr = ":8081"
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
