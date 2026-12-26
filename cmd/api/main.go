// Command api serves the hotel reservation REST API.
//
//	api                     serve HTTP (HTTP_ADDR) and run the background jobs
//	api migrate up|down|status   on every shard (SHARD_URLS)
//	api shards init         set up every shard's id sequences (§9)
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
	"github.com/zeayush/hotel-reservation-go/internal/config"
	"github.com/zeayush/hotel-reservation-go/internal/httpapi"
	"github.com/zeayush/hotel-reservation-go/internal/lock"
	"github.com/zeayush/hotel-reservation-go/internal/notify"
	"github.com/zeayush/hotel-reservation-go/internal/payment"
	"github.com/zeayush/hotel-reservation-go/internal/platform/clock"
	"github.com/zeayush/hotel-reservation-go/internal/platform/ids"
	"github.com/zeayush/hotel-reservation-go/internal/platform/logging"
	"github.com/zeayush/hotel-reservation-go/internal/platform/run"
	"github.com/zeayush/hotel-reservation-go/internal/refund"
	"github.com/zeayush/hotel-reservation-go/internal/reminders"
	"github.com/zeayush/hotel-reservation-go/internal/sharded"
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
  api migrate up|down|status   manage the schema, on every shard
  api shards init              set up the id sequences of every shard (after migrate up)
  api healthcheck              probe /healthz on this host`

func main() { os.Exit(runMain(os.Args[1:])) }

// runMain is main with an exit code. It isn't called run: that name is the
// imported platform/run package.
func runMain(args []string) int {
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
	case args[0] == "shards" && len(args) == 2 && args[1] == "init":
		err = shardsInit(ctx, cfg, log)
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
	archiveEvery         = 24 * time.Hour
)

func serve(ctx context.Context, cfg config.Config, log *slog.Logger) error {
	n := len(cfg.PG.Shards)
	log.Info("starting api", slog.String("version", version), slog.Int("shards", n))

	stores := make([]*postgres.Store, n)
	var pools []*pgxpool.Pool
	defer func() {
		for _, p := range pools {
			p.Close()
		}
	}()
	for k, url := range cfg.PG.Shards {
		pool, err := openPool(ctx, url, cfg.PG, true)
		if err != nil {
			return fmt.Errorf("shard %d: %w", k, err)
		}
		pools = append(pools, pool)
		stores[k] = postgres.New(pool)
		// With N > 1 an id names its shard only if `api shards init` ran.
		if err := stores[k].CheckShard(ctx, k, n); err != nil {
			return fmt.Errorf("%w (run: api shards init)", err)
		}
	}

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
	// The fake is the only provider (§6.2): in memory, lost on restart.
	payments := payment.NewFake()
	policies := refund.DefaultRegistry()
	common := sharded.Common{
		Clock:    clk,
		IDs:      ids.V7{},
		Locker:   lock.NewRedis(rdb, clk),
		Payments: payments,
		Policies: policies,
		Notifier: notifier,
		Booking: booking.Config{
			LockTTL:              cfg.Booking.LockTTL,
			LockWait:             cfg.Booking.LockWait,
			HoldTTL:              cfg.Booking.HoldTTL,
			HoldGrace:            cfg.Booking.HoldGrace,
			OptimisticMaxRetries: cfg.Booking.OptimisticMaxRetries,
			ArchiveAfter:         cfg.ArchiveAfter,
			PublicURL:            cfg.Notify.PublicURL,
			CheckinReminderLead:  cfg.Notify.CheckinReminderLead,
			HoldReminderLead:     cfg.Notify.HoldReminderLead,
		},
		OfferTTL:   cfg.Waitlist.OfferTTL,
		WindowDays: cfg.InventoryWindowDays,
		Log:        log,
	}
	var slotCache *cache.Cache
	if cfg.Cache.Enabled {
		slotCache = cache.New(rdb, cfg.Cache.TTL)
		common.Cache = slotCache // set only when enabled: a nil *Cache in the interface would not be nil
	} else {
		log.Info("inventory cache disabled (CACHE_ENABLED=false): availability reads Postgres")
	}
	shards := make([]*sharded.Shard, n)
	for k, st := range stores {
		shards[k] = sharded.NewShard(k, n, st, common)
	}
	set := sharded.New(shards)

	var fakeCheckout httpapi.FakeCheckoutFunc
	if cfg.DevEndpoints {
		fakeCheckout = payments.Checkout
		log.Warn("dev endpoints enabled: POST /v1/dev/fake-checkout/{order_id}")
	}
	srv := httpapi.New(httpapi.Deps{
		Log:            log,
		Clock:          clk,
		IDs:            ids.V7{},
		Catalog:        set.Catalog,
		Rates:          set.Rates,
		Inventory:      set.Inventory,
		Booking:        set.Booking,
		Waitlist:       set.Waitlist,
		PingPostgres:   pingAll(stores),
		PingRedis:      func(ctx context.Context) error { return rdb.Ping(ctx).Err() },
		FakeCheckout:   fakeCheckout,
		AdminKey:       cfg.AdminAPIKey.Reveal(),
		RequestTimeout: cfg.RequestTimeout,
	})

	// The background jobs (§7) live as long as the server, one of each per
	// shard (§9). They stop when it has drained, so nothing they do races the
	// shutdown of the pools.
	jobCtx, stopJobs := context.WithCancel(context.WithoutCancel(ctx))
	var jobs sync.WaitGroup
	defer func() {
		stopJobs()
		jobs.Wait()
	}()
	for _, sh := range set.Shards() {
		startJobs(jobCtx, &jobs, sh, n, cfg, log)
	}
	if slotCache != nil {
		name := consumerName()
		consumer := cache.NewConsumer(rdb, slotCache, cfg.Cache.Stream, cfg.Cache.Group, name, log)
		log.Info("cdc consumer starting", slog.String("stream", cfg.Cache.Stream),
			slog.String("group", cfg.Cache.Group), slog.String("consumer", name))
		jobs.Go(func() { _ = consumer.Run(jobCtx) })
	}

	return srv.Run(ctx, cfg.HTTPAddr, cfg.ShutdownDrain)
}

// startJobs runs shard sh's jobs (§7). With one shard the names are plain.
func startJobs(ctx context.Context, jobs *sync.WaitGroup, sh *sharded.Shard, n int, cfg config.Config, log *slog.Logger) {
	log = log.With(slog.Int("shard", sh.Index))
	every := func(name string, interval time.Duration, fn func(context.Context) error) {
		if n > 1 {
			name = fmt.Sprintf("%s/shard%d", name, sh.Index)
		}
		jobs.Go(func() { _ = run.Every(ctx, name, interval, log, fn) })
	}
	every("expiry", expiryEvery, func(ctx context.Context) error {
		_, err := sh.Booking.ExpireHolds(ctx) // each expiry is logged
		return err
	})
	every("refunds", refundsEvery, func(ctx context.Context) error {
		n, err := sh.Booking.RetryRefunds(ctx)
		if n > 0 {
			log.Info("owed refunds settled", slog.Int("count", n))
		}
		return err
	})
	every("inventory_window", inventoryWindowEvery, func(ctx context.Context) error {
		n, err := sh.Inventory.FillWindow(ctx)
		if n > 0 {
			log.Info("inventory window filled", slog.Int64("slots", n), slog.Int("days", cfg.InventoryWindowDays))
		}
		return err
	})
	every("reminders", remindersEvery, func(ctx context.Context) error {
		res, err := sh.Reminders.Run(ctx)
		if res != (reminders.Result{}) {
			log.Info("notifications", slog.Int("sent", res.Sent), slog.Int("skipped", res.Skipped),
				slog.Int("failed", res.Failed), slog.Int("retrying", res.Retrying))
		}
		return err
	})
	every("waitlist", waitlistEvery, func(ctx context.Context) error {
		n, err := sh.Waitlist.PromoteAll(ctx)
		if n > 0 {
			log.Info("waitlist offers made", slog.Int("count", n))
		}
		return err
	})
	every("archive", archiveEvery, func(ctx context.Context) error {
		n, err := sh.Booking.ArchiveFinished(ctx)
		if n > 0 {
			log.Info("reservations archived", slog.Int("count", n))
		}
		return err
	})
}

// pingAll is /readyz's Postgres check: every shard must answer.
func pingAll(stores []*postgres.Store) httpapi.PingFunc {
	return func(ctx context.Context) error {
		for k, st := range stores {
			if err := st.Ping(ctx); err != nil {
				return fmt.Errorf("shard %d: %w", k, err)
			}
		}
		return nil
	}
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
func openPool(ctx context.Context, url config.Secret, c config.PGConfig, withStatementTimeout bool) (*pgxpool.Pool, error) {
	pc, err := pgxpool.ParseConfig(url.Reveal())
	if err != nil {
		// pgx redacts the password in parse errors.
		return nil, fmt.Errorf("parse database URL: %w", err)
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

// migrate runs cmd on every shard (§9), in shard order.
func migrate(ctx context.Context, cfg config.Config, log *slog.Logger, cmd string) error {
	for k, url := range cfg.PG.Shards {
		if err := migrateShard(ctx, url, cfg.PG, log.With(slog.Int("shard", k)), cmd); err != nil {
			return fmt.Errorf("shard %d: %w", k, err)
		}
	}
	return nil
}

func migrateShard(ctx context.Context, url config.Secret, c config.PGConfig, log *slog.Logger, cmd string) error {
	pool, err := openPool(ctx, url, c, false)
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

// shardsInit sets up every shard's id sequences (§9): on shard k of N they
// yield only ids with id % N = k. Run it after migrate up; it is idempotent.
func shardsInit(ctx context.Context, cfg config.Config, log *slog.Logger) error {
	n := len(cfg.PG.Shards)
	for k, url := range cfg.PG.Shards {
		pool, err := openPool(ctx, url, cfg.PG, false)
		if err != nil {
			return fmt.Errorf("shard %d: %w", k, err)
		}
		err = postgres.New(pool).InitShard(ctx, k, n)
		pool.Close()
		if err != nil {
			return err
		}
		log.Info("shard ready", slog.Int("shard", k), slog.Int("of", n))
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
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil) //nolint:gosec // the host is our own HTTP_ADDR
	if err != nil {
		fmt.Fprintln(os.Stderr, "healthcheck:", err)
		return exitFailed
	}
	resp, err := http.DefaultClient.Do(req) //nolint:gosec // as above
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
