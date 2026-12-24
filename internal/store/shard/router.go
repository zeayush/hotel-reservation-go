// Package shard routes by hotel (the book's sharding, IMPLEMENTATION_PLAN.md
// §9). A hotel's shard is hotel_id % N; room type and room ids are made on
// their hotel's shard with the same residue, and reservation and waitlist
// UUIDs carry the shard in their last byte (ids.Sharded). Router is generic:
// cmd/api and internal/sharded route per-shard service sets with it.
package shard

import (
	"github.com/google/uuid"

	"github.com/zeayush/hotel-reservation-go/internal/platform/ids"
)

// Router picks one of N shards.
type Router[T any] struct {
	shards []T
}

// New returns a Router over shards, in shard order. It panics on none: a
// wiring bug.
func New[T any](shards []T) *Router[T] {
	if len(shards) == 0 {
		panic("shard.New: no shards")
	}
	return &Router[T]{shards: append([]T(nil), shards...)}
}

// N is the number of shards.
func (r *Router[T]) N() int { return len(r.shards) }

// Index is id's shard: id % N, never negative. An invalid id (≤ 0) still
// lands on a shard, whose service rejects it.
func (r *Router[T]) Index(id int64) int {
	n := int64(len(r.shards))
	return int((id%n + n) % n)
}

// ByHotel is the hotel's shard.
func (r *Router[T]) ByHotel(id int64) T { return r.shards[r.Index(id)] }

// ByRoomType is the room type's shard: its hotel's.
func (r *Router[T]) ByRoomType(id int64) T { return r.shards[r.Index(id)] }

// ByRoom is the room's shard: its hotel's.
func (r *Router[T]) ByRoom(id int64) T { return r.shards[r.Index(id)] }

// ByUUID is the shard a reservation or waitlist entry was made on.
func (r *Router[T]) ByUUID(id uuid.UUID) T { return r.shards[ids.ShardOf(id, len(r.shards))] }

// At is shard k.
func (r *Router[T]) At(k int) T { return r.shards[k] }

// All is every shard, in order, for cross-shard reads and the jobs.
func (r *Router[T]) All() []T { return append([]T(nil), r.shards...) }
