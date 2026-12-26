package postgres

import (
	"errors"
	"testing"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/testutil/pgtest"
)

func TestFirstID(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		max  int64
		k, n int
		want int64
	}{
		{0, 0, 2, 2},
		{0, 1, 2, 1},
		{0, 0, 1, 1},
		{5, 0, 1, 6},
		{4, 0, 2, 6},
		{4, 1, 2, 5},
		{5, 1, 2, 7},
		{7, 2, 3, 8},
	} {
		if got := firstID(tt.max, tt.k, tt.n); got != tt.want {
			t.Errorf("firstID(%d, %d, %d) = %d, want %d", tt.max, tt.k, tt.n, got, tt.want)
		}
	}
}

func TestInitShard_IDsCarryTheShard(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s := New(pgtest.New(t))
	if err := s.CheckShard(ctx, 1, 2); !errors.Is(err, ErrShardNotInitialized) {
		t.Errorf("check before init = %v, want ErrShardNotInitialized", err)
	}
	for range 2 { // idempotent
		if err := s.InitShard(ctx, 1, 2); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.CheckShard(ctx, 1, 2); err != nil {
		t.Errorf("check after init = %v", err)
	}
	for i := range 3 {
		h, err := s.CreateHotel(ctx, domain.Hotel{Name: "H", Timezone: "Asia/Kolkata", CheckinTime: domain.TimeOfDay{Hour: 14}})
		if err != nil {
			t.Fatal(err)
		}
		rt, err := s.CreateRoomType(ctx, domain.RoomType{HotelID: h.ID, Name: "D", PricePaise: 1, RefundPolicy: []byte(`{"name":"full"}`)})
		if err != nil {
			t.Fatal(err)
		}
		if h.ID%2 != 1 || rt.ID%2 != 1 {
			t.Errorf("hotel %d: ids %d, %d; want odd (shard 1 of 2)", i, h.ID, rt.ID)
		}
	}
	if n, err := s.HotelCount(ctx); err != nil || n != 3 {
		t.Errorf("hotel count = %d, %v", n, err)
	}
	// Init again after rows exist: the sequence continues past them.
	if err := s.InitShard(ctx, 1, 2); err != nil {
		t.Fatal(err)
	}
	if h, err := s.CreateHotel(ctx, domain.Hotel{Name: "H4", Timezone: "Asia/Kolkata", CheckinTime: domain.TimeOfDay{Hour: 14}}); err != nil || h.ID != 7 {
		t.Errorf("after re-init: hotel %d, %v; want 7", h.ID, err)
	}
	// Shard 0 of 2 refuses this database: it holds odd ids.
	if err := s.InitShard(ctx, 0, 2); !errors.Is(err, ErrForeignIDs) {
		t.Errorf("init as shard 0 = %v, want ErrForeignIDs", err)
	}
	if err := s.CheckShard(ctx, 0, 2); !errors.Is(err, ErrForeignIDs) {
		t.Errorf("check as shard 0 = %v, want ErrForeignIDs", err)
	}
}
