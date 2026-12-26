package ids

import "github.com/google/uuid"

// Sharded stamps shard Shard of N into the last byte of Gen's IDs
// (IMPLEMENTATION_PLAN.md §9), so a reservation or waitlist entry names its
// shard: ShardOf(id, N) = Shard. The byte is random in a v7 UUID, so nothing
// else about the ID changes. With N <= 1 the IDs are Gen's, untouched.
type Sharded struct {
	Gen      Gen
	Shard, N int
}

// New implements Gen.
func (s Sharded) New() uuid.UUID {
	id := s.Gen.New()
	if s.N > 1 {
		id[15] = stamp(id[15], s.Shard, s.N)
	}
	return id
}

// stamp returns the byte nearest b, at or below it, whose residue mod n is k.
func stamp(b byte, k, n int) byte {
	v := int(b)/n*n + k
	if v > 255 {
		v -= n
	}
	return byte(v) //nolint:gosec // 0 <= v <= 255 for 0 <= k < n <= 256
}

// ShardOf is the shard an ID was made on, out of n.
func ShardOf(id uuid.UUID, n int) int {
	if n <= 1 {
		return 0
	}
	return int(id[15]) % n
}
