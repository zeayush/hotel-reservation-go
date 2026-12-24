// Package cache is the book's inventory cache (F21, IMPLEMENTATION_PLAN.md
// §8): each slot's counts in a Redis hash, written only through a version
// guard, by the CDC consumer and by fills after a miss. The booking path never
// reads it.
package cache

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

// DefaultTTL is CACHE_TTL's default.
const DefaultTTL = 24 * time.Hour

//go:embed scripts/put.lua
var putSrc string

// put runs EVALSHA and falls back to EVAL on NOSCRIPT.
var put = redis.NewScript(putSrc)

// fields are the hash fields, in the order Slots reads them.
var fields = []string{"inv", "reserved", "pct", "version"}

// Cache reads and writes slot counts.
type Cache struct {
	rdb redis.UniversalClient
	ttl time.Duration
}

// New returns a Cache whose keys live ttl after their last write. It panics
// on a nil client: a wiring bug.
func New(rdb redis.UniversalClient, ttl time.Duration) *Cache {
	if rdb == nil {
		panic("cache.New: nil client")
	}
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	return &Cache{rdb: rdb, ttl: ttl}
}

// Key is a slot's key: the book's hotelID_roomTypeID_{date}. The braces are a
// Redis Cluster hash tag, so a hotel's keys share a slot.
func Key(hotelID, roomTypeID int64, d domain.Date) string {
	return fmt.Sprintf("inv:{%d}_%d_%s", hotelID, roomTypeID, d)
}

func (c *Cache) args(s domain.Slot) []any {
	return []any{s.TotalInventory, s.TotalReserved, s.OverbookingPct, s.Version, c.ttl.Milliseconds()}
}

// Put writes s if its version is newer than the cached one, and reports
// whether it did.
func (c *Cache) Put(ctx context.Context, s domain.Slot) (bool, error) {
	n, err := put.Run(ctx, c.rdb, []string{Key(s.HotelID, s.RoomTypeID, s.Date)}, c.args(s)...).Int64()
	if err != nil {
		return false, fmt.Errorf("cache put: %w", err)
	}
	return n == 1, nil
}

// Fill writes slots read from Postgres after a miss, each through the same
// guard, in one pipeline.
func (c *Cache) Fill(ctx context.Context, slots []domain.Slot) error {
	if len(slots) == 0 {
		return nil
	}
	// Load once so the pipeline can use EVALSHA: a NOSCRIPT inside a
	// pipeline can't fall back the way Run does.
	if err := put.Load(ctx, c.rdb).Err(); err != nil {
		return fmt.Errorf("cache fill: %w", err)
	}
	pipe := c.rdb.Pipeline()
	for _, s := range slots {
		put.EvalSha(ctx, pipe, []string{Key(s.HotelID, s.RoomTypeID, s.Date)}, c.args(s)...)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("cache fill: %w", err)
	}
	return nil
}

// Delete drops a slot's key (a deleted row).
func (c *Cache) Delete(ctx context.Context, hotelID, roomTypeID int64, d domain.Date) error {
	if err := c.rdb.Del(ctx, Key(hotelID, roomTypeID, d)).Err(); err != nil {
		return fmt.Errorf("cache delete: %w", err)
	}
	return nil
}

// Slots reads the nights [from, to) of each room type of the hotel with one
// HMGET pipeline. complete is false if any night is missing: the caller reads
// Postgres instead, since a partial answer can't tell "no slot" from "not
// cached".
func (c *Cache) Slots(ctx context.Context, hotelID int64, roomTypes []int64, from, to domain.Date) ([]domain.Slot, bool, error) {
	nights := domain.Nights(from, to)
	if len(roomTypes) == 0 || len(nights) == 0 {
		return nil, true, nil
	}
	type want struct {
		rt int64
		d  domain.Date
	}
	pipe := c.rdb.Pipeline()
	wants := make([]want, 0, len(roomTypes)*len(nights))
	cmds := make([]*redis.SliceCmd, 0, cap(wants))
	for _, rt := range roomTypes {
		for _, d := range nights {
			wants = append(wants, want{rt, d})
			cmds = append(cmds, pipe.HMGet(ctx, Key(hotelID, rt, d), fields...))
		}
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return nil, false, fmt.Errorf("cache read: %w", err)
	}
	out := make([]domain.Slot, 0, len(cmds))
	for i, cmd := range cmds {
		s, ok, err := parse(cmd.Val())
		if err != nil {
			return nil, false, fmt.Errorf("cache read %s: %w", Key(hotelID, wants[i].rt, wants[i].d), err)
		}
		if !ok {
			return nil, false, nil
		}
		s.HotelID, s.RoomTypeID, s.Date = hotelID, wants[i].rt, wants[i].d
		out = append(out, s)
	}
	return out, true, nil
}

var errMalformed = errors.New("malformed cache entry")

// parse reads HMGET's answer for fields. ok is false if the key is missing
// or partly written.
func parse(vals []any) (domain.Slot, bool, error) {
	if len(vals) != len(fields) {
		return domain.Slot{}, false, errMalformed
	}
	n := make([]int64, len(vals))
	for i, v := range vals {
		str, ok := v.(string)
		if !ok {
			return domain.Slot{}, false, nil // nil: not cached
		}
		x, err := strconv.ParseInt(str, 10, 64)
		if err != nil {
			return domain.Slot{}, false, fmt.Errorf("%w: %s=%q", errMalformed, fields[i], str)
		}
		n[i] = x
	}
	return domain.Slot{
		TotalInventory: int(n[0]), TotalReserved: int(n[1]), OverbookingPct: int(n[2]), Version: n[3],
	}, true, nil
}
