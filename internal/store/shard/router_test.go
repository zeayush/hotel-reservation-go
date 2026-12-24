package shard

import (
	"testing"

	"github.com/zeayush/hotel-reservation-go/internal/platform/ids"
)

func TestRouter(t *testing.T) {
	t.Parallel()
	r := New([]string{"s0", "s1", "s2"})
	for _, tt := range []struct {
		id   int64
		want string
	}{{1, "s1"}, {2, "s2"}, {3, "s0"}, {300, "s0"}, {0, "s0"}, {-1, "s2"}} {
		if got := r.ByHotel(tt.id); got != tt.want {
			t.Errorf("ByHotel(%d) = %s, want %s", tt.id, got, tt.want)
		}
		if r.ByRoomType(tt.id) != tt.want || r.ByRoom(tt.id) != tt.want {
			t.Errorf("room type / room %d not on its hotel's shard", tt.id)
		}
	}
	for k := range 3 {
		id := ids.Sharded{Gen: ids.V7{}, Shard: k, N: 3}.New()
		if got := r.ByUUID(id); got != r.At(k) {
			t.Errorf("ByUUID on shard %d = %s", k, got)
		}
	}
	all := r.All()
	all[0] = "changed"
	if r.At(0) != "s0" || r.N() != 3 {
		t.Error("All must return a copy")
	}
}

func TestRouter_OneShard(t *testing.T) {
	t.Parallel()
	r := New([]int{7})
	if r.ByHotel(12345) != 7 || r.ByUUID(ids.V7{}.New()) != 7 {
		t.Error("one shard must take everything")
	}
}
