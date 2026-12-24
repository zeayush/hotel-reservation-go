package ids

import (
	"testing"

	"github.com/google/uuid"
)

func TestSharded_StampsTheShard(t *testing.T) {
	t.Parallel()
	for _, n := range []int{2, 3, 7} {
		for k := range n {
			g := Sharded{Gen: V7{}, Shard: k, N: n}
			for range 200 {
				id := g.New()
				if got := ShardOf(id, n); got != k {
					t.Fatalf("n=%d k=%d: ShardOf(%s) = %d", n, k, id, got)
				}
				if id.Version() != 7 || id.Variant() != uuid.RFC4122 {
					t.Fatalf("stamping broke the UUID: %s", id)
				}
			}
		}
	}
	for b := range 256 {
		for _, n := range []int{2, 3, 255} {
			for k := range n {
				if s := stamp(byte(b), k, n); int(s)%n != k {
					t.Fatalf("stamp(%d, %d, %d) = %d", b, k, n, s)
				}
			}
		}
	}
}

func TestSharded_OneShardLeavesIDsAlone(t *testing.T) {
	t.Parallel()
	seq := &Seq{}
	want := (&Seq{}).New()
	if got := (Sharded{Gen: seq, N: 1}).New(); got != want {
		t.Errorf("N=1 changed the ID: %s, want %s", got, want)
	}
	if ShardOf(want, 1) != 0 {
		t.Error("ShardOf with one shard must be 0")
	}
}
