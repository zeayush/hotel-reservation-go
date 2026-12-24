// Package config reads the process environment once, at start-up, into typed and
// validated structs. No other package reads environment variables.
//
// Each section is added on the day the code that reads it is built
// (IMPLEMENTATION_PLAN.md, config entry).
package config

import (
	"fmt"
	"log/slog"
	"net"
	"strings"
	"time"
)

// Secret is a configuration value that must never be printed or logged.
// Every formatting path (%v, %s, %q, %#v, slog, JSON) yields "[redacted]".
type Secret string

const redacted = "[redacted]"

// String implements fmt.Stringer.
func (Secret) String() string { return redacted }

// GoString implements fmt.GoStringer, so %#v doesn't print the raw value.
func (Secret) GoString() string { return redacted }

// LogValue implements slog.LogValuer.
func (Secret) LogValue() slog.Value { return slog.StringValue(redacted) }

// MarshalText implements encoding.TextMarshaler, which JSON encoding uses too.
func (Secret) MarshalText() ([]byte, error) { return []byte(redacted), nil }

// Reveal returns the raw value. Call it only where the secret is used.
func (s Secret) Reveal() string { return string(s) }

// Config is the whole process configuration.
type Config struct {
	HTTPAddr  string
	LogFormat string
	LogLevel  slog.Level
	// Replica names this process in the X-Served-By header, for the racer's table.
	Replica string

	// RequestTimeout is the per-request context deadline (PLAN.md §11, A15).
	RequestTimeout time.Duration
	// ShutdownDrain is how long /readyz reports 503 before the listener closes,
	// so nginx stops routing to this replica first (A15).
	ShutdownDrain time.Duration

	// AdminAPIKey guards the admin routes (X-Admin-Key).
	AdminAPIKey Secret
	// DevEndpoints enables the dev-only routes and knobs: fake payments, the
	// X-Chaos-Pause header, the naive strategy.
	DevEndpoints bool

	PG      PGConfig
	Redis   RedisConfig
	Booking BookingConfig
}

// BookingConfig tunes the hold path (PLAN.md §12, A2).
type BookingConfig struct {
	Strategy   string // lock | optimistic | naive
	NaiveDelay time.Duration

	LockTTL  time.Duration
	LockWait time.Duration
	// LockTxGuard bounds the hold transaction by the lease deadline minus 1s.
	LockTxGuard          bool
	HoldTTL              time.Duration
	OptimisticMaxRetries int
}

// PGConfig configures the Postgres pool.
type PGConfig struct {
	URL              Secret // contains the password
	MaxConns         int32
	StatementTimeout time.Duration
}

// RedisConfig configures the Redis client.
type RedisConfig struct {
	URL Secret // may contain a password
}

// Load reads and validates the configuration from getenv (os.Getenv in main, a
// map lookup in tests). It reports every problem at once.
func Load(getenv func(string) string) (Config, error) {
	r := &reader{get: getenv}
	c := Config{
		HTTPAddr:       r.str("HTTP_ADDR", ":8080"),
		LogFormat:      strings.ToLower(r.str("LOG_FORMAT", "json")),
		Replica:        r.str("REPLICA", "local"),
		RequestTimeout: r.dur("REQUEST_TIMEOUT", 10*time.Second),
		ShutdownDrain:  r.dur("SHUTDOWN_DRAIN", 5*time.Second),
		AdminAPIKey:    r.requiredSecret("ADMIN_API_KEY"),
		DevEndpoints:   r.bool("ENABLE_DEV_ENDPOINTS", false),
		PG: PGConfig{
			URL:              r.requiredSecret("DATABASE_URL"),
			MaxConns:         int32(r.int("DB_MAX_CONNS", 20)), //nolint:gosec // range-checked below
			StatementTimeout: r.dur("DB_STATEMENT_TIMEOUT", 5*time.Second),
		},
		Redis: RedisConfig{
			URL: Secret(r.str("REDIS_URL", "redis://localhost:6380/0")),
		},
		Booking: BookingConfig{
			Strategy:             strings.ToLower(r.str("BOOKING_STRATEGY", "lock")),
			NaiveDelay:           r.dur("NAIVE_DELAY", 50*time.Millisecond),
			LockTTL:            r.dur("LOCK_TTL", 5*time.Second),
			LockWait:             r.dur("LOCK_WAIT", 2*time.Second),
			LockTxGuard:          r.bool("LOCK_TX_GUARD", true),
			HoldTTL:              r.dur("HOLD_TTL", 10*time.Minute),
			OptimisticMaxRetries: r.int("OPTIMISTIC_MAX_RETRIES", 5),
		},
	}

	level := r.str("LOG_LEVEL", "info")
	if err := c.LogLevel.UnmarshalText([]byte(level)); err != nil {
		r.fail("LOG_LEVEL", "want debug, info, warn or error, got %q", level)
	}
	if c.LogFormat != "json" && c.LogFormat != "text" {
		r.fail("LOG_FORMAT", "want json or text, got %q", c.LogFormat)
	}
	if _, _, err := net.SplitHostPort(c.HTTPAddr); err != nil {
		r.fail("HTTP_ADDR", "want host:port or :port, got %q", c.HTTPAddr)
	}
	if c.RequestTimeout <= 0 {
		r.fail("REQUEST_TIMEOUT", "must be positive")
	}
	if c.ShutdownDrain < 0 {
		r.fail("SHUTDOWN_DRAIN", "must not be negative")
	}
	if n := c.PG.MaxConns; n < 1 || n > 500 {
		r.fail("DB_MAX_CONNS", "want 1..500, got %d", n)
	}
	if c.PG.StatementTimeout < 0 {
		r.fail("DB_STATEMENT_TIMEOUT", "must not be negative (0 = no limit)")
	}
	if k := c.AdminAPIKey.Reveal(); k != "" && len(k) < 16 {
		r.fail("ADMIN_API_KEY", "must be at least 16 characters")
	}
	validateBooking(r, c.Booking, c.DevEndpoints)

	if err := r.err(); err != nil {
		return Config{}, fmt.Errorf("config:\n%w", err)
	}
	return c, nil
}

func validateBooking(r *reader, b BookingConfig, dev bool) {
	switch b.Strategy {
	case "lock", "optimistic":
	case "naive":
		if !dev {
			// Broken on purpose: never one typo away in production.
			r.fail("BOOKING_STRATEGY", "naive needs ENABLE_DEV_ENDPOINTS=true")
		}
	default:
		r.fail("BOOKING_STRATEGY", "want lock, optimistic or naive, got %q", b.Strategy)
	}
	if b.NaiveDelay < 0 || b.NaiveDelay > 5*time.Second {
		r.fail("NAIVE_DELAY", "want 0..5s, got %s", b.NaiveDelay)
	}
	if b.LockTTL <= 0 || b.LockTTL > time.Minute {
		r.fail("LOCK_TTL", "want (0, 1m], got %s", b.LockTTL)
	}
	if b.LockTxGuard && b.LockTTL <= time.Second {
		// The guard's deadline is TTL - 1s (A2).
		r.fail("LOCK_TTL", "must be over 1s while LOCK_TX_GUARD=true, got %s", b.LockTTL)
	}
	if b.LockWait < 0 {
		r.fail("LOCK_WAIT", "must not be negative")
	}
	if b.HoldTTL < time.Minute || b.HoldTTL > 24*time.Hour {
		r.fail("HOLD_TTL", "want 1m..24h, got %s", b.HoldTTL)
	}
	if n := b.OptimisticMaxRetries; n < 1 || n > 20 {
		r.fail("OPTIMISTIC_MAX_RETRIES", "want 1..20, got %d", n)
	}
}
