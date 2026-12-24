//go:build cdc

package cdccheck

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/zeayush/hotel-reservation-go/internal/cache"
	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/store/postgres"
)

const within = 2 * time.Second

func env(t *testing.T, key, def string) string {
	t.Helper()
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	if def == "" {
		t.Fatalf("%s is not set (make loads it from .env)", key)
	}
	return def
}

func TestCDC_EndToEnd(t *testing.T) {
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, env(t, "DATABASE_URL", ""))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	opt, err := redis.ParseURL(env(t, "REDIS_URL", "redis://localhost:6380/0"))
	if err != nil {
		t.Fatal(err)
	}
	rdb := redis.NewClient(opt)
	t.Cleanup(func() { _ = rdb.Close() })

	// Our own consumer in the API's group: whichever of us reads an event,
	// the cache gets it.
	c := cache.New(rdb, time.Hour)
	consumer := cache.NewConsumer(rdb, c, env(t, "CDC_STREAM", cache.DefaultStream), env(t, "CDC_GROUP", cache.DefaultGroup),
		"cdc-check", slog.New(slog.NewTextHandler(os.Stderr, nil)))
	cctx, stop := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})
	go func() { defer close(done); _ = consumer.Run(cctx) }()
	t.Cleanup(func() { stop(); <-done })

	s := postgres.New(pool)
	h, err := s.CreateHotel(ctx, domain.Hotel{
		Name: fmt.Sprintf("cdc-check %d", time.Now().UnixNano()), Timezone: "Asia/Kolkata", CheckinTime: domain.TimeOfDay{Hour: 14},
	})
	if err != nil {
		t.Fatal(err)
	}
	rt, err := s.CreateRoomType(ctx, domain.RoomType{HotelID: h.ID, Name: "Deluxe", PricePaise: 100, RefundPolicy: json.RawMessage(`{"name":"full"}`)})
	if err != nil {
		t.Fatal(err)
	}
	night := domain.DateOf(time.Now(), time.UTC).AddDays(400)

	if _, err := s.UpsertSlots(ctx, rt.ID, night, night, 5); err != nil {
		t.Fatal(err)
	}
	waitFor(t, c, h.ID, rt.ID, night, func(sl domain.Slot) bool { return sl.TotalInventory == 5 }, "the new slot")

	if _, err := s.PatchSlot(ctx, rt.ID, night, 8); err != nil {
		t.Fatal(err)
	}
	waitFor(t, c, h.ID, rt.ID, night, func(sl domain.Slot) bool { return sl.TotalInventory == 8 }, "the patched slot")
}

func waitFor(t *testing.T, c *cache.Cache, hotel, rt int64, night domain.Date, ok func(domain.Slot) bool, what string) {
	t.Helper()
	start := time.Now()
	for time.Since(start) < within {
		slots, complete, err := c.Slots(t.Context(), hotel, []int64{rt}, night, night.AddDays(1))
		if err == nil && complete && ok(slots[0]) {
			t.Logf("%s reached the cache in %s", what, time.Since(start).Round(time.Millisecond))
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%s didn't reach the cache within %s (is Debezium up? make up-cdc; docker compose logs debezium)", what, within)
}
