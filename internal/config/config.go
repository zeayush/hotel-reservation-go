// Package config reads the process environment once, at start-up, into typed and
// validated structs. No other package reads environment variables.
//
// The variables are IMPLEMENTATION_PLAN.md §11's. Each is added on the day
// the code that reads it is built.
package config

import (
	"fmt"
	"log/slog"
	"net"
	"net/url"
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

	// RequestTimeout is the per-request context deadline (§10, N10).
	RequestTimeout time.Duration
	// ShutdownDrain is how long /readyz reports 503 before the listener closes,
	// so a load balancer stops routing here first (N10).
	ShutdownDrain time.Duration

	// AdminAPIKey guards the admin routes (X-Admin-Key).
	AdminAPIKey Secret
	// DevEndpoints enables the dev-only routes: the fake provider's checkout
	// page, POST /v1/dev/fake-checkout/{order_id}.
	DevEndpoints bool

	// InventoryWindowDays is how many nights ahead the window job keeps slots
	// for (F3; the book's two years).
	InventoryWindowDays int
	// ArchiveAfter is how long after its stay a finished reservation moves to
	// the archive table (F23).
	ArchiveAfter time.Duration

	PG       PGConfig
	Redis    RedisConfig
	Booking  BookingConfig
	Waitlist WaitlistConfig
	Notify   NotifyConfig
	Cache    CacheConfig
}

// CacheConfig configures the inventory cache and its CDC consumer (§8).
type CacheConfig struct {
	Enabled bool
	TTL     time.Duration
	// Stream is Debezium's Redis stream for room_inventory; Group the
	// consumer group the API instances share.
	Stream string
	Group  string
}

// WaitlistConfig tunes the waitlist (§6.6).
type WaitlistConfig struct {
	// OfferTTL is how long an offered guest has to pay.
	OfferTTL time.Duration
}

// Notifier values.
const (
	NotifierLog  = "log"
	NotifierHTTP = "http"
)

// NotifyConfig configures the notifications (§7).
type NotifyConfig struct {
	// Notifier is "log" (write them to the log) or "http"
	// (notification-system-go).
	Notifier string
	BaseURL  string
	APIKey   Secret
	// PublicURL is the base of the pay and offer links in notifications.
	PublicURL           string
	CheckinReminderLead time.Duration
	HoldReminderLead    time.Duration
}

// BookingConfig tunes the hold path (§5).
type BookingConfig struct {
	LockTTL              time.Duration
	LockWait             time.Duration
	HoldTTL              time.Duration
	HoldGrace            time.Duration
	OptimisticMaxRetries int
}

// MaxShards bounds SHARD_URLS.
const MaxShards = 64

// PGConfig configures the Postgres pools, one per shard (§9).
type PGConfig struct {
	URL Secret // DATABASE_URL: shard 0; contains the password
	// Shards is SHARD_URLS in shard order, or just URL. Shards[0] = URL.
	Shards           []Secret
	MaxConns         int32 // per shard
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
		HTTPAddr:            r.str("HTTP_ADDR", ":8081"), // 8080 is notification-system-go's
		LogFormat:           strings.ToLower(r.str("LOG_FORMAT", "json")),
		RequestTimeout:      r.dur("REQUEST_TIMEOUT", 10*time.Second),
		ShutdownDrain:       r.dur("SHUTDOWN_DRAIN", 5*time.Second),
		AdminAPIKey:         r.requiredSecret("ADMIN_API_KEY"),
		DevEndpoints:        r.bool("ENABLE_DEV_ENDPOINTS", false),
		InventoryWindowDays: r.int("INVENTORY_WINDOW_DAYS", 730),
		ArchiveAfter:        r.dur("ARCHIVE_AFTER", 365*24*time.Hour),
		PG: PGConfig{
			URL:              r.requiredSecret("DATABASE_URL"),
			MaxConns:         int32(r.int("DB_MAX_CONNS", 20)), //nolint:gosec // range-checked below
			StatementTimeout: r.dur("DB_STATEMENT_TIMEOUT", 5*time.Second),
		},
		Redis: RedisConfig{
			URL: Secret(r.str("REDIS_URL", "redis://localhost:6380/0")),
		},
		Booking: BookingConfig{
			LockTTL:              r.dur("LOCK_TTL", 5*time.Second),
			LockWait:             r.dur("LOCK_WAIT", 2*time.Second),
			HoldTTL:              r.dur("HOLD_TTL", 10*time.Minute),
			HoldGrace:            r.dur("HOLD_GRACE", time.Minute),
			OptimisticMaxRetries: r.int("OPTIMISTIC_MAX_RETRIES", 5),
		},
		Waitlist: WaitlistConfig{
			OfferTTL: r.dur("WAITLIST_OFFER_TTL", 30*time.Minute),
		},
		Cache: CacheConfig{
			Enabled: r.bool("CACHE_ENABLED", true),
			TTL:     r.dur("CACHE_TTL", 24*time.Hour),
			Stream:  r.str("CDC_STREAM", "hotel.public.room_inventory"),
			Group:   r.str("CDC_GROUP", "hotel-api"),
		},
		Notify: NotifyConfig{
			Notifier:            strings.ToLower(r.str("NOTIFIER", NotifierLog)),
			BaseURL:             r.str("NOTIFY_BASE_URL", ""),
			APIKey:              Secret(r.str("NOTIFY_API_KEY", "")),
			PublicURL:           strings.TrimRight(r.str("PUBLIC_URL", "http://localhost:8081"), "/"),
			CheckinReminderLead: r.dur("CHECKIN_REMINDER_LEAD", 24*time.Hour),
			HoldReminderLead:    r.dur("HOLD_REMINDER_LEAD", 2*time.Minute),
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
	c.PG.Shards = shardURLs(r, c.PG.URL)
	if k := c.AdminAPIKey.Reveal(); k != "" && len(k) < 16 {
		r.fail("ADMIN_API_KEY", "must be at least 16 characters")
	}
	if n := c.InventoryWindowDays; n < 1 || n > 3650 {
		r.fail("INVENTORY_WINDOW_DAYS", "want 1..3650, got %d", n)
	}
	if d := c.ArchiveAfter; d < 48*time.Hour {
		r.fail("ARCHIVE_AFTER", "want at least 48h, got %s", d)
	}
	validateBooking(r, c.Booking)
	if t := c.Waitlist.OfferTTL; t < time.Minute || t > 24*time.Hour {
		r.fail("WAITLIST_OFFER_TTL", "want 1m..24h, got %s", t)
	}
	validateNotify(r, c.Notify, c.Booking.HoldTTL)
	if t := c.Cache.TTL; t < time.Minute || t > 7*24*time.Hour {
		r.fail("CACHE_TTL", "want 1m..168h, got %s", t)
	}
	if c.Cache.Stream == "" {
		r.fail("CDC_STREAM", "must not be empty")
	}
	if c.Cache.Group == "" {
		r.fail("CDC_GROUP", "must not be empty")
	}

	if err := r.err(); err != nil {
		return Config{}, fmt.Errorf("config:\n%w", err)
	}
	return c, nil
}

func validateBooking(r *reader, b BookingConfig) {
	if b.LockTTL <= 0 || b.LockTTL > time.Minute {
		r.fail("LOCK_TTL", "want (0, 1m], got %s", b.LockTTL)
	}
	if b.LockWait < 0 {
		r.fail("LOCK_WAIT", "must not be negative")
	}
	if b.HoldTTL < time.Minute || b.HoldTTL > 24*time.Hour {
		r.fail("HOLD_TTL", "want 1m..24h, got %s", b.HoldTTL)
	}
	if b.HoldGrace < 0 || b.HoldGrace > time.Hour {
		r.fail("HOLD_GRACE", "want 0..1h, got %s", b.HoldGrace)
	}
	if n := b.OptimisticMaxRetries; n < 1 || n > 20 {
		r.fail("OPTIMISTIC_MAX_RETRIES", "want 1..20, got %d", n)
	}
}

// shardURLs reads SHARD_URLS: comma-separated, shard 0 first, which must be
// DATABASE_URL. Unset, the one shard is DATABASE_URL.
func shardURLs(r *reader, shard0 Secret) []Secret {
	raw := strings.TrimSpace(r.str("SHARD_URLS", ""))
	if raw == "" {
		return []Secret{shard0}
	}
	parts := strings.Split(raw, ",")
	out := make([]Secret, 0, len(parts))
	for i, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			r.fail("SHARD_URLS", "shard %d is empty", i)
			continue
		}
		out = append(out, Secret(p))
	}
	switch {
	case len(out) > MaxShards:
		r.fail("SHARD_URLS", "at most %d shards, got %d", MaxShards, len(out))
	case len(out) > 0 && shard0 != "" && out[0] != shard0:
		r.fail("SHARD_URLS", "shard 0 must be DATABASE_URL")
	}
	return out
}

func validateNotify(r *reader, n NotifyConfig, holdTTL time.Duration) {
	switch n.Notifier {
	case NotifierLog:
	case NotifierHTTP:
		if !isHTTPURL(n.BaseURL) {
			r.fail("NOTIFY_BASE_URL", "NOTIFIER=http needs an http(s) URL, got %q", n.BaseURL)
		}
		if n.APIKey.Reveal() == "" {
			r.fail("NOTIFY_API_KEY", "NOTIFIER=http needs it")
		}
	default:
		r.fail("NOTIFIER", "want log or http, got %q", n.Notifier)
	}
	if !isHTTPURL(n.PublicURL) {
		r.fail("PUBLIC_URL", "want an http(s) URL, got %q", n.PublicURL)
	}
	if d := n.CheckinReminderLead; d < 0 || d > 7*24*time.Hour {
		r.fail("CHECKIN_REMINDER_LEAD", "want 0..168h, got %s", d)
	}
	if d := n.HoldReminderLead; d < 0 || d >= holdTTL {
		r.fail("HOLD_REMINDER_LEAD", "want 0 up to HOLD_TTL (%s), got %s", holdTTL, d)
	}
}

func isHTTPURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}
