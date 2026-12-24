package postgres

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

func TestRooms_CRUD(t *testing.T) {
	t.Parallel()
	s, _, h, rt := fixture(t)
	ctx := t.Context()
	floor := 1

	r, err := s.CreateRoom(ctx, domain.Room{HotelID: h.ID, RoomTypeID: rt.ID, Number: "101", Floor: &floor, Available: true})
	if err != nil {
		t.Fatal(err)
	}
	if r.ID == 0 || r.Number != "101" || r.Floor == nil || *r.Floor != 1 || !r.Available {
		t.Errorf("created = %+v", r)
	}

	// The number is unique within the hotel.
	_, err = s.CreateRoom(ctx, domain.Room{HotelID: h.ID, RoomTypeID: rt.ID, Number: "101", Available: true})
	if !errors.Is(err, domain.ErrConflict) {
		t.Errorf("duplicate number: %v, want ErrConflict", err)
	}

	// A room type of another hotel is not found here.
	other, err := s.CreateHotel(ctx, domain.Hotel{Name: "Other", Timezone: "Asia/Kolkata"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.CreateRoom(ctx, domain.Room{HotelID: other.ID, RoomTypeID: rt.ID, Number: "1", Available: true})
	if !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("room type from another hotel: %v, want ErrNotFound", err)
	}

	r.Available, r.Floor = false, nil
	got, err := s.UpdateRoom(ctx, r)
	if err != nil || got.Available || got.Floor != nil {
		t.Errorf("update = %+v, %v", got, err)
	}
	if got, err := s.Room(ctx, r.ID); err != nil || got.Available {
		t.Errorf("Room = %+v, %v", got, err)
	}

	list, err := s.RoomsForHotel(ctx, h.ID)
	if err != nil || len(list) != 1 {
		t.Errorf("RoomsForHotel = %+v, %v", list, err)
	}

	if err := s.DeleteRoom(ctx, r.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Room(ctx, r.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("Room after delete: %v", err)
	}
	// A deleted room's number is free again.
	if _, err := s.CreateRoom(ctx, domain.Room{HotelID: h.ID, RoomTypeID: rt.ID, Number: "101", Available: true}); err != nil {
		t.Errorf("reuse a deleted room's number: %v", err)
	}
}

func TestUpdateRoom_MovesOnlyWithinItsHotel(t *testing.T) {
	t.Parallel()
	s, _, h, rt := fixture(t)
	ctx := t.Context()
	r, err := s.CreateRoom(ctx, domain.Room{HotelID: h.ID, RoomTypeID: rt.ID, Number: "101", Available: true})
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.CreateHotel(ctx, domain.Hotel{Name: "Other", Timezone: "Asia/Kolkata"})
	if err != nil {
		t.Fatal(err)
	}
	otherRT, err := s.CreateRoomType(ctx, domain.RoomType{HotelID: other.ID, Name: "X", RefundPolicy: json.RawMessage(`{"name":"full"}`)})
	if err != nil {
		t.Fatal(err)
	}
	r.RoomTypeID = otherRT.ID
	if _, err := s.UpdateRoom(ctx, r); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("move to another hotel's room type: %v, want ErrNotFound", err)
	}
}
