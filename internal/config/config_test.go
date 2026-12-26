package config

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func env(kv map[string]string) func(string) string {
	return func(k string) string { return kv[k] }
}

func valid() map[string]string {
	return map[string]string{
		"ADMIN_API_KEY": "0123456789abcdef",
		"DATABASE_URL":  "postgres://hotel:hotel@localhost:5433/hotel",
	}
}

func TestLoad_Defaults(t *testing.T) {
	t.Parallel()
	c, err := Load(env(valid()))
	if err != nil {
		t.Fatal(err)
	}
	if c.HTTPAddr != ":8081" || c.LogFormat != "json" || c.LogLevel != slog.LevelInfo || c.InventoryWindowDays != 730 ||
		c.ArchiveAfter != 365*24*time.Hour {
		t.Errorf("core defaults: %+v", c)
	}
	if c.RequestTimeout != 10*time.Second || c.PG.MaxConns != 20 || c.DevEndpoints {
		t.Errorf("defaults: timeout %s, conns %d, dev %v", c.RequestTimeout, c.PG.MaxConns, c.DevEndpoints)
	}
}

func TestLoad_ReportsEveryErrorAtOnce(t *testing.T) {
	t.Parallel()
	_, err := Load(env(map[string]string{
		"LOG_LEVEL":       "loud",
		"REQUEST_TIMEOUT": "10",
		"DB_MAX_CONNS":    "0",
	}))
	if err == nil {
		t.Fatal("want an error")
	}
	for _, want := range []string{"ADMIN_API_KEY", "DATABASE_URL", "LOG_LEVEL", "REQUEST_TIMEOUT", "DB_MAX_CONNS"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error doesn't mention %s:\n%v", want, err)
		}
	}
}

func TestLoad_ShortAdminKey(t *testing.T) {
	t.Parallel()
	e := valid()
	e["ADMIN_API_KEY"] = "short"
	if _, err := Load(env(e)); err == nil || !strings.Contains(err.Error(), "ADMIN_API_KEY") {
		t.Errorf("got %v", err)
	}
}

func TestLoad_Booking(t *testing.T) {
	t.Parallel()
	c, err := Load(env(valid()))
	if err != nil {
		t.Fatal(err)
	}
	b := c.Booking
	if b.LockTTL != 5*time.Second || b.LockWait != 2*time.Second ||
		b.HoldTTL != 10*time.Minute || b.HoldGrace != time.Minute || b.OptimisticMaxRetries != 5 {
		t.Errorf("booking defaults = %+v", b)
	}

	tests := []struct {
		name string
		set  map[string]string
		want string // "" = valid
	}{
		{"short TTL", map[string]string{"LOCK_TTL": "1s"}, ""},
		{"zero TTL", map[string]string{"LOCK_TTL": "0s"}, "LOCK_TTL"},
		{"hold too short", map[string]string{"HOLD_TTL": "30s"}, "HOLD_TTL"},
		{"no grace", map[string]string{"HOLD_GRACE": "0s"}, ""},
		{"negative grace", map[string]string{"HOLD_GRACE": "-1s"}, "HOLD_GRACE"},
		{"no retries", map[string]string{"OPTIMISTIC_MAX_RETRIES": "0"}, "OPTIMISTIC_MAX_RETRIES"},
		{"negative wait", map[string]string{"LOCK_WAIT": "-1s"}, "LOCK_WAIT"},
		{"no window", map[string]string{"INVENTORY_WINDOW_DAYS": "0"}, "INVENTORY_WINDOW_DAYS"},
		{"archive too soon", map[string]string{"ARCHIVE_AFTER": "1h"}, "ARCHIVE_AFTER"},
		{"short window", map[string]string{"INVENTORY_WINDOW_DAYS": "30"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			e := valid()
			for k, v := range tt.set {
				e[k] = v
			}
			_, err := Load(env(e))
			switch {
			case tt.want == "" && err != nil:
				t.Errorf("want valid, got %v", err)
			case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)):
				t.Errorf("want an error on %s, got %v", tt.want, err)
			}
		})
	}
}

func TestLoad_WaitlistAndNotify(t *testing.T) {
	t.Parallel()
	c, err := Load(env(valid()))
	if err != nil {
		t.Fatal(err)
	}
	n := c.Notify
	if c.Waitlist.OfferTTL != 30*time.Minute || n.Notifier != NotifierLog || n.PublicURL != "http://localhost:8081" ||
		n.CheckinReminderLead != 24*time.Hour || n.HoldReminderLead != 2*time.Minute {
		t.Errorf("defaults: waitlist %+v, notify %+v", c.Waitlist, n)
	}
	if len(c.PG.Shards) != 1 || c.PG.Shards[0] != c.PG.URL {
		t.Errorf("shards default = %d, want just DATABASE_URL", len(c.PG.Shards))
	}
	if k := c.Cache; !k.Enabled || k.TTL != 24*time.Hour || k.Stream != "hotel.public.room_inventory" || k.Group != "hotel-api" {
		t.Errorf("cache defaults = %+v", k)
	}

	tests := []struct {
		name string
		set  map[string]string
		want string // "" = valid
	}{
		{"http notifier", map[string]string{"NOTIFIER": "http", "NOTIFY_BASE_URL": "http://localhost:8080", "NOTIFY_API_KEY": "k"}, ""},
		{"http without url", map[string]string{"NOTIFIER": "http", "NOTIFY_API_KEY": "k"}, "NOTIFY_BASE_URL"},
		{"http without key", map[string]string{"NOTIFIER": "HTTP", "NOTIFY_BASE_URL": "http://localhost:8080"}, "NOTIFY_API_KEY"},
		{"unknown notifier", map[string]string{"NOTIFIER": "smtp"}, "NOTIFIER"},
		{"bad public url", map[string]string{"PUBLIC_URL": "localhost:8081"}, "PUBLIC_URL"},
		{"public url slash", map[string]string{"PUBLIC_URL": "https://hotel.example/"}, ""},
		{"offer too short", map[string]string{"WAITLIST_OFFER_TTL": "10s"}, "WAITLIST_OFFER_TTL"},
		{"no reminders", map[string]string{"CHECKIN_REMINDER_LEAD": "0s", "HOLD_REMINDER_LEAD": "0s"}, ""},
		{"hold lead past ttl", map[string]string{"HOLD_REMINDER_LEAD": "10m"}, "HOLD_REMINDER_LEAD"},
		{"cache off", map[string]string{"CACHE_ENABLED": "false"}, ""},
		{"two shards", map[string]string{"SHARD_URLS": "postgres://hotel:hotel@localhost:5433/hotel, postgres://x/hotel_shard1"}, ""},
		{"shard 0 not DATABASE_URL", map[string]string{"SHARD_URLS": "postgres://x/a,postgres://x/b"}, "SHARD_URLS"},
		{"empty shard", map[string]string{"SHARD_URLS": "postgres://hotel:hotel@localhost:5433/hotel,,postgres://x/b"}, "SHARD_URLS"},
		{"cache ttl too short", map[string]string{"CACHE_TTL": "1s"}, "CACHE_TTL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			e := valid()
			for k, v := range tt.set {
				e[k] = v
			}
			_, err := Load(env(e))
			switch {
			case tt.want == "" && err != nil:
				t.Errorf("want valid, got %v", err)
			case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)):
				t.Errorf("want an error on %s, got %v", tt.want, err)
			}
		})
	}
}

func TestSecret_NeverPrints(t *testing.T) {
	t.Parallel()
	s := Secret("hunter2-hunter2-hunter2")
	b, _ := json.Marshal(struct{ S Secret }{s})
	for _, got := range []string{
		fmt.Sprint(s), fmt.Sprintf("%v %s %q %#v", s, s, s, s), string(b), s.LogValue().String(),
	} {
		if strings.Contains(got, "hunter2") {
			t.Errorf("secret leaked: %s", got)
		}
	}
	if s.Reveal() != "hunter2-hunter2-hunter2" {
		t.Error("Reveal lost the value")
	}
}
