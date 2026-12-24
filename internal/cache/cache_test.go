package cache

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/testutil/redistest"
)

func TestMain(m *testing.M) { redistest.Main(m) }

var night = domain.NewDate(2027, 1, 10)

func slot(version int64, reserved int) domain.Slot {
	return domain.Slot{
		HotelID: 7, RoomTypeID: 42, Date: night, TotalInventory: 10, TotalReserved: reserved, OverbookingPct: 10, Version: version,
	}
}

func TestKey(t *testing.T) {
	t.Parallel()
	if k := Key(7, 42, night); k != "inv:{7}_42_2027-01-10" {
		t.Errorf("key = %s", k)
	}
}

// The guard (§8): only a newer version writes.
func TestPut_VersionGuard(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	rdb := redistest.New(t)
	c := New(rdb, time.Hour)

	for _, step := range []struct {
		s     domain.Slot
		wrote bool
	}{
		{slot(5, 3), true},  // empty: written
		{slot(4, 1), false}, // older: ignored
		{slot(5, 9), false}, // same version (a replay): ignored
		{slot(6, 4), true},  // newer: written
	} {
		wrote, err := c.Put(ctx, step.s)
		if err != nil || wrote != step.wrote {
			t.Errorf("put v%d = %v, %v; want %v", step.s.Version, wrote, err, step.wrote)
		}
	}
	got, complete, err := c.Slots(ctx, 7, []int64{42}, night, night.AddDays(1))
	if err != nil || !complete || len(got) != 1 {
		t.Fatalf("slots = %+v, %v, %v", got, complete, err)
	}
	if got[0] != slot(6, 4) {
		t.Errorf("cached = %+v, want %+v", got[0], slot(6, 4))
	}
	if got[0].Available() != 7 {
		t.Errorf("available = %d, want 11 - 4", got[0].Available())
	}
	if ttl := rdb.PTTL(ctx, Key(7, 42, night)).Val(); ttl <= 0 || ttl > time.Hour {
		t.Errorf("ttl = %s", ttl)
	}
}

func TestSlots_IncompleteOnAnyMiss(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := New(redistest.New(t), time.Hour)
	if err := c.Fill(ctx, []domain.Slot{slot(1, 0)}); err != nil {
		t.Fatal(err)
	}
	if _, complete, err := c.Slots(ctx, 7, []int64{42}, night, night.AddDays(2)); err != nil || complete {
		t.Errorf("two nights with one cached: complete %v, %v", complete, err)
	}
	if _, complete, _ := c.Slots(ctx, 7, []int64{42, 43}, night, night.AddDays(1)); complete {
		t.Error("a second room type with nothing cached reported complete")
	}
	if got, complete, _ := c.Slots(ctx, 7, []int64{42}, night, night.AddDays(1)); !complete || got[0].Version != 1 {
		t.Errorf("the filled night = %+v, %v", got, complete)
	}
	// A fill older than what is cached doesn't win either.
	if _, err := c.Put(ctx, slot(3, 2)); err != nil {
		t.Fatal(err)
	}
	if err := c.Fill(ctx, []domain.Slot{slot(2, 9)}); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := c.Slots(ctx, 7, []int64{42}, night, night.AddDays(1)); got[0].Version != 3 {
		t.Errorf("after a stale fill: version %d, want 3", got[0].Version)
	}
}

func TestSlots_RedisDown(t *testing.T) {
	t.Parallel()
	dead := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", DialTimeout: 100 * time.Millisecond, MaxRetries: -1})
	t.Cleanup(func() { _ = dead.Close() })
	if _, _, err := New(dead, time.Hour).Slots(t.Context(), 7, []int64{42}, night, night.AddDays(1)); err == nil {
		t.Error("want an error with Redis down")
	}
}

// event is a Debezium change event as the Redis sink writes it
// (message.format=extended).
func event(t *testing.T, op string, before, after *row) map[string]any {
	t.Helper()
	v, err := json.Marshal(map[string]any{"op": op, "before": before, "after": after, "ts_ms": 1})
	if err != nil {
		t.Fatal(err)
	}
	return map[string]any{"key": `{"room_type_id":42,"stay_date":0}`, "value": string(v)}
}

func dbRow(version int64, reserved int) *row {
	return &row{
		HotelID: 7, RoomTypeID: 42, StayDate: night.Time().Unix() / 86400,
		TotalInventory: 10, TotalReserved: reserved, OverbookingPct: 10, Version: version,
	}
}

func TestParseEvent(t *testing.T) {
	t.Parallel()
	ch, err := parseEvent(event(t, "u", dbRow(4, 3), dbRow(5, 4)))
	if err != nil || ch.op != opUpsert || ch.slot != slot(5, 4) {
		t.Errorf("update = %+v, %v; want %+v", ch, err, slot(5, 4))
	}
	// Compact format: one field named after the key; schemas enabled: payload.
	v, _ := json.Marshal(map[string]any{"schema": map[string]any{}, "payload": map[string]any{"op": "c", "after": dbRow(0, 0)}})
	if ch, err := parseEvent(map[string]any{`{"room_type_id":42}`: string(v)}); err != nil || ch.op != opUpsert || ch.slot.Date != night {
		t.Errorf("compact with schema = %+v, %v", ch, err)
	}
	if ch, err := parseEvent(event(t, "d", dbRow(5, 4), nil)); err != nil || ch.op != opDelete {
		t.Errorf("delete = %+v, %v", ch, err)
	}
	if ch, err := parseEvent(event(t, "d", &row{RoomTypeID: 42, StayDate: 1}, nil)); err != nil || ch.op != opNone {
		t.Errorf("delete with a key-only before = %+v, %v; want nothing to do", ch, err)
	}
	if ch, err := parseEvent(map[string]any{"key": "{}", "value": ""}); err != nil || ch.op != opNone {
		t.Errorf("tombstone = %+v, %v", ch, err)
	}
	for _, bad := range []map[string]any{
		{"key": "{}", "value": "not json"},
		event(t, "u", nil, nil),
		event(t, "x", nil, dbRow(1, 0)),
	} {
		if _, err := parseEvent(bad); err == nil {
			t.Errorf("parse %v: want an error", bad)
		}
	}
}

// The consumer, fed by the test as Debezium would feed it.
func TestConsumer_AppliesInOrderAndAcks(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	rdb := redistest.New(t)
	c := New(rdb, time.Hour)
	stream := fmt.Sprintf("test.%s", t.Name())
	cons := NewConsumer(rdb, c, stream, DefaultGroup, "test-1", slog.New(slog.DiscardHandler))

	add := func(values map[string]any) {
		t.Helper()
		if err := rdb.XAdd(ctx, &redis.XAddArgs{Stream: stream, Values: values}).Err(); err != nil {
			t.Fatal(err)
		}
	}
	add(event(t, "u", nil, dbRow(5, 4)))
	add(map[string]any{"key": "{}", "value": "garbage"}) // skipped, acknowledged
	add(event(t, "u", nil, dbRow(3, 1)))                 // a replayed old event
	add(event(t, "u", nil, dbRow(6, 5)))

	drain(t, cons)
	got, complete, err := c.Slots(ctx, 7, []int64{42}, night, night.AddDays(1))
	if err != nil || !complete || got[0] != slot(6, 5) {
		t.Fatalf("cached = %+v, %v, %v; want v6", got, complete, err)
	}
	if n := rdb.XLen(ctx, stream).Val(); n != 0 {
		t.Errorf("%d entries left in the stream; want all acknowledged and deleted", n)
	}
	if p := rdb.XPending(ctx, stream, DefaultGroup).Val(); p.Count != 0 {
		t.Errorf("%d pending", p.Count)
	}

	add(event(t, "d", dbRow(6, 5), nil))
	drain(t, cons)
	if _, complete, _ := c.Slots(ctx, 7, []int64{42}, night, night.AddDays(1)); complete {
		t.Error("a delete left the key")
	}
}

// An entry another consumer read and never acknowledged is claimed.
func TestConsumer_ClaimsAbandonedEntries(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	rdb := redistest.New(t)
	c := New(rdb, time.Hour)
	stream := fmt.Sprintf("test.%s", t.Name())
	if err := rdb.XGroupCreateMkStream(ctx, stream, DefaultGroup, "0").Err(); err != nil {
		t.Fatal(err)
	}
	if err := rdb.XAdd(ctx, &redis.XAddArgs{Stream: stream, Values: event(t, "u", nil, dbRow(2, 1))}).Err(); err != nil {
		t.Fatal(err)
	}
	// "dead" reads it and dies.
	if err := rdb.XReadGroup(ctx, &redis.XReadGroupArgs{
		Group: DefaultGroup, Consumer: "dead", Streams: []string{stream, ">"}, Count: 10,
	}).Err(); err != nil {
		t.Fatal(err)
	}
	cons := NewConsumer(rdb, c, stream, DefaultGroup, "alive", slog.New(slog.DiscardHandler))
	cons.pending = false
	// claimIdle is a minute; claim with no idle bound to keep the test fast.
	msgs, _, err := rdb.XAutoClaim(ctx, &redis.XAutoClaimArgs{
		Stream: stream, Group: DefaultGroup, Consumer: "alive", MinIdle: 0, Start: "0-0", Count: 10,
	}).Result()
	if err != nil || len(msgs) != 1 {
		t.Fatalf("claim = %d, %v", len(msgs), err)
	}
	if err := cons.apply(ctx, msgs); err != nil {
		t.Fatal(err)
	}
	if got, complete, _ := c.Slots(ctx, 7, []int64{42}, night, night.AddDays(1)); !complete || got[0].Version != 2 {
		t.Errorf("after the claim: %+v", got)
	}
}

// drain steps the consumer until a read finds nothing new.
func drain(t *testing.T, c *Consumer) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	c.lastClaim = time.Now() // no claim pass in tests: claimIdle is a minute
	for range 10 {
		before := c.rdb.XLen(ctx, c.stream).Val()
		if err := c.step(ctx); err != nil {
			t.Fatal(err)
		}
		if before == 0 && !c.pending {
			return
		}
	}
	t.Fatal("the consumer didn't drain the stream")
}
