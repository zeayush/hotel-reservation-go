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
	if c.HTTPAddr != ":8080" || c.LogFormat != "json" || c.LogLevel != slog.LevelInfo {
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
	if b.Strategy != "lock" || b.NaiveDelay != 50*time.Millisecond ||
		b.LockTTL != 5*time.Second || b.LockWait != 2*time.Second || !b.LockTxGuard ||
		b.HoldTTL != 10*time.Minute || b.OptimisticMaxRetries != 5 {
		t.Errorf("booking defaults = %+v", b)
	}

	tests := []struct {
		name string
		set  map[string]string
		want string // "" = valid
	}{
		{"guard needs TTL over 1s", map[string]string{"LOCK_TTL": "1s"}, "LOCK_TTL"},
		{"guard off allows 1s", map[string]string{"LOCK_TTL": "1s", "LOCK_TX_GUARD": "false"}, ""},
		{"hold too short", map[string]string{"HOLD_TTL": "30s"}, "HOLD_TTL"},
		{"no retries", map[string]string{"OPTIMISTIC_MAX_RETRIES": "0"}, "OPTIMISTIC_MAX_RETRIES"},
		{"negative wait", map[string]string{"LOCK_WAIT": "-1s"}, "LOCK_WAIT"},
		{"optimistic", map[string]string{"BOOKING_STRATEGY": "Optimistic"}, ""},
		{"unknown strategy", map[string]string{"BOOKING_STRATEGY": "mutex"}, "BOOKING_STRATEGY"},
		{"naive outside dev", map[string]string{"BOOKING_STRATEGY": "naive"}, "BOOKING_STRATEGY"},
		{"naive in dev", map[string]string{"BOOKING_STRATEGY": "naive", "ENABLE_DEV_ENDPOINTS": "true"}, ""},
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
