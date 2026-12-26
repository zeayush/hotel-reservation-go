package cache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/platform/logging"
)

// Consumer defaults (§8, §11).
const (
	DefaultStream = "hotel.public.room_inventory"
	DefaultGroup  = "hotel-api"
)

const (
	readCount  = 100
	readBlock  = 2 * time.Second
	claimEvery = 30 * time.Second
	claimIdle  = time.Minute
	maxBackoff = 30 * time.Second
)

// Consumer is the CDC consumer (§8): it reads Debezium's change events for
// room_inventory from a Redis stream, with a consumer group, and writes each
// row's new counts through the version guard.
type Consumer struct {
	rdb    redis.UniversalClient
	cache  *Cache
	stream string
	group  string
	name   string
	log    *slog.Logger

	// pending is true while the consumer re-reads its own unacknowledged
	// entries (ID "0") before new ones (">").
	pending   bool
	lastClaim time.Time
}

// NewConsumer returns a consumer named name (unique per process) in group.
func NewConsumer(rdb redis.UniversalClient, c *Cache, stream, group, name string, log *slog.Logger) *Consumer {
	if rdb == nil || c == nil || log == nil || stream == "" || group == "" || name == "" {
		panic("cache.NewConsumer: missing dependency")
	}
	return &Consumer{rdb: rdb, cache: c, stream: stream, group: group, name: name, log: log, pending: true}
}

// Run consumes until ctx ends. Redis errors are logged and retried with
// backoff; Run returns only ctx's error.
func (c *Consumer) Run(ctx context.Context) error {
	backoff := time.Second
	for ctx.Err() == nil {
		if err := c.step(ctx); err != nil && ctx.Err() == nil {
			c.log.WarnContext(ctx, "cdc consumer: retrying", slog.Duration("in", backoff), logging.Err(err))
			select {
			case <-ctx.Done():
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, maxBackoff)
			continue
		}
		backoff = time.Second
	}
	return ctx.Err()
}

// step is one read: it creates the group if needed, claims abandoned entries
// now and then, reads a batch and applies it.
func (c *Consumer) step(ctx context.Context) error {
	if time.Since(c.lastClaim) >= claimEvery {
		if err := c.claim(ctx); err != nil {
			return err
		}
	}
	id := ">"
	if c.pending {
		id = "0"
	}
	streams, err := c.rdb.XReadGroup(ctx, &redis.XReadGroupArgs{
		Group: c.group, Consumer: c.name, Streams: []string{c.stream, id}, Count: readCount, Block: readBlock,
	}).Result()
	switch {
	case errors.Is(err, redis.Nil):
		return nil // nothing new within readBlock
	case err != nil && strings.HasPrefix(err.Error(), "NOGROUP"):
		return c.createGroup(ctx)
	case err != nil:
		return fmt.Errorf("read %s: %w", c.stream, err)
	}
	var msgs []redis.XMessage
	for _, s := range streams {
		msgs = append(msgs, s.Messages...)
	}
	if c.pending && len(msgs) == 0 {
		c.pending = false // own backlog done: new entries from now on
		return nil
	}
	return c.apply(ctx, msgs)
}

func (c *Consumer) createGroup(ctx context.Context) error {
	// From the start of the stream: an entry written before the group existed
	// still counts, and the guard makes replays harmless.
	err := c.rdb.XGroupCreateMkStream(ctx, c.stream, c.group, "0").Err()
	if err != nil && !strings.HasPrefix(err.Error(), "BUSYGROUP") {
		return fmt.Errorf("create group %s on %s: %w", c.group, c.stream, err)
	}
	c.pending = true
	return nil
}

// claim takes over entries another consumer read but never acknowledged
// (it died), once they have been idle claimIdle.
func (c *Consumer) claim(ctx context.Context) error {
	c.lastClaim = time.Now()
	start := "0-0"
	for {
		msgs, next, err := c.rdb.XAutoClaim(ctx, &redis.XAutoClaimArgs{
			Stream: c.stream, Group: c.group, Consumer: c.name, MinIdle: claimIdle, Start: start, Count: readCount,
		}).Result()
		switch {
		case err != nil && strings.HasPrefix(err.Error(), "NOGROUP"):
			return c.createGroup(ctx)
		case err != nil:
			return fmt.Errorf("claim on %s: %w", c.stream, err)
		}
		if err := c.apply(ctx, msgs); err != nil {
			return err
		}
		if next == "0-0" || next == "" {
			return nil
		}
		start = next
	}
}

// apply writes each entry, then acknowledges and deletes it. It stops at the
// first Redis error: that entry and the rest stay pending and are read again.
func (c *Consumer) apply(ctx context.Context, msgs []redis.XMessage) error {
	for _, m := range msgs {
		if err := c.handle(ctx, m); err != nil {
			c.pending = true
			return err
		}
		pipe := c.rdb.Pipeline()
		pipe.XAck(ctx, c.stream, c.group, m.ID)
		pipe.XDel(ctx, c.stream, m.ID)
		if _, err := pipe.Exec(ctx); err != nil {
			c.pending = true
			return fmt.Errorf("ack %s: %w", m.ID, err)
		}
	}
	return nil
}

// handle applies one entry. A malformed one is logged and dropped (nil), so
// it can't block the stream; only a Redis error is returned.
func (c *Consumer) handle(ctx context.Context, m redis.XMessage) error {
	ch, err := parseEvent(m.Values)
	if err != nil {
		c.log.WarnContext(ctx, "cdc consumer: skipping a bad event", slog.String("id", m.ID), logging.Err(err))
		return nil
	}
	switch ch.op {
	case opNone:
		return nil
	case opDelete:
		return c.cache.Delete(ctx, ch.slot.HotelID, ch.slot.RoomTypeID, ch.slot.Date)
	case opUpsert:
		_, err := c.cache.Put(ctx, ch.slot)
		return err
	}
	return nil
}

type op int

const (
	opNone   op = iota // a tombstone or a truncate: nothing to apply
	opUpsert           // create, update or snapshot read
	opDelete
)

type change struct {
	op   op
	slot domain.Slot
}

// row is a room_inventory row as Debezium's JSON converter writes it, without
// schemas. A DATE is days since 1970-01-01.
type row struct {
	HotelID        int64 `json:"hotel_id"`
	RoomTypeID     int64 `json:"room_type_id"`
	StayDate       int64 `json:"stay_date"`
	TotalInventory int   `json:"total_inventory"`
	TotalReserved  int   `json:"total_reserved"`
	OverbookingPct int   `json:"overbooking_pct"`
	Version        int64 `json:"version"`
}

func (r row) slot() domain.Slot {
	return domain.Slot{
		HotelID: r.HotelID, RoomTypeID: r.RoomTypeID,
		Date:           domain.DateFromTime(time.Unix(r.StayDate*86400, 0).UTC()),
		TotalInventory: r.TotalInventory, TotalReserved: r.TotalReserved, OverbookingPct: r.OverbookingPct,
		Version: r.Version,
	}
}

type envelope struct {
	Op     string          `json:"op"`
	Before *row            `json:"before"`
	After  *row            `json:"after"`
	Inner  json.RawMessage `json:"payload"` // set when schemas are enabled
}

var errBadEvent = errors.New("bad cdc event")

// parseEvent reads one stream entry. Debezium's Redis sink writes fields
// "key" and "value" (message.format=extended), or a single field named after
// the key (compact).
func parseEvent(values map[string]any) (change, error) {
	raw, ok := values["value"]
	if !ok && len(values) == 1 {
		for _, v := range values {
			raw = v
		}
	}
	str, _ := raw.(string)
	if str == "" || str == "null" {
		return change{op: opNone}, nil // a tombstone
	}
	var e envelope
	if err := json.Unmarshal([]byte(str), &e); err != nil {
		return change{}, fmt.Errorf("%w: %w", errBadEvent, err)
	}
	if len(e.Inner) > 0 {
		var inner envelope
		if err := json.Unmarshal(e.Inner, &inner); err != nil {
			return change{}, fmt.Errorf("%w: payload: %w", errBadEvent, err)
		}
		e = inner
	}
	switch e.Op {
	case "c", "u", "r":
		if e.After == nil {
			return change{}, fmt.Errorf("%w: op %s without after", errBadEvent, e.Op)
		}
		return change{op: opUpsert, slot: e.After.slot()}, nil
	case "d":
		if e.Before == nil {
			return change{}, fmt.Errorf("%w: delete without before", errBadEvent)
		}
		// With the default replica identity, before has only the primary key
		// (room_type_id, stay_date), not hotel_id, so the key can't be named.
		// Nothing here deletes slots; a manual delete ends with CACHE_TTL.
		if e.Before.HotelID == 0 {
			return change{op: opNone}, nil
		}
		return change{op: opDelete, slot: e.Before.slot()}, nil
	case "t", "m":
		return change{op: opNone}, nil
	}
	return change{}, fmt.Errorf("%w: op %q", errBadEvent, e.Op)
}
