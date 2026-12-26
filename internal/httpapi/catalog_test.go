package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/zeayush/hotel-reservation-go/internal/catalog"
	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

// fakeCatalog returns what its fields say. A nil func field fails the test if
// called.
type fakeCatalog struct {
	t *testing.T

	createHotel    func(catalog.HotelInput) (domain.Hotel, error)
	hotels         func() ([]domain.Hotel, error)
	updateHotel    func(id int64, in catalog.HotelInput) (domain.Hotel, error)
	deleted        []int64 // what the Delete* methods were called with
	deleteErr      error
	createRoomType func(hotelID int64, in catalog.RoomTypeInput) (domain.RoomType, error)
	createRoom     func(hotelID int64, in catalog.RoomInput) (domain.Room, error)
	rooms          func(hotelID int64) ([]domain.Room, error)
}

func (f *fakeCatalog) unexpected(name string) { f.t.Fatalf("unexpected %s", name) }

func (f *fakeCatalog) CreateHotel(_ context.Context, in catalog.HotelInput) (domain.Hotel, error) {
	if f.createHotel == nil {
		f.unexpected("CreateHotel")
	}
	return f.createHotel(in)
}

func (f *fakeCatalog) Hotel(context.Context, int64) (domain.Hotel, error) {
	f.unexpected("Hotel")
	return domain.Hotel{}, nil
}

func (f *fakeCatalog) Hotels(context.Context) ([]domain.Hotel, error) {
	if f.hotels == nil {
		f.unexpected("Hotels")
	}
	return f.hotels()
}

func (f *fakeCatalog) UpdateHotel(_ context.Context, id int64, in catalog.HotelInput) (domain.Hotel, error) {
	if f.updateHotel == nil {
		f.unexpected("UpdateHotel")
	}
	return f.updateHotel(id, in)
}

func (f *fakeCatalog) del(id int64) error {
	f.deleted = append(f.deleted, id)
	return f.deleteErr
}

func (f *fakeCatalog) DeleteHotel(_ context.Context, id int64) error    { return f.del(id) }
func (f *fakeCatalog) DeleteRoomType(_ context.Context, id int64) error { return f.del(id) }
func (f *fakeCatalog) DeleteRoom(_ context.Context, id int64) error     { return f.del(id) }

func (f *fakeCatalog) CreateRoomType(_ context.Context, hotelID int64, in catalog.RoomTypeInput) (domain.RoomType, error) {
	if f.createRoomType == nil {
		f.unexpected("CreateRoomType")
	}
	return f.createRoomType(hotelID, in)
}

func (f *fakeCatalog) RoomType(context.Context, int64) (domain.RoomType, error) {
	f.unexpected("RoomType")
	return domain.RoomType{}, nil
}

func (f *fakeCatalog) RoomTypes(context.Context, int64) ([]domain.RoomType, error) {
	f.unexpected("RoomTypes")
	return nil, nil
}

func (f *fakeCatalog) UpdateRoomType(context.Context, int64, catalog.RoomTypeInput) (domain.RoomType, error) {
	f.unexpected("UpdateRoomType")
	return domain.RoomType{}, nil
}

func (f *fakeCatalog) CreateRoom(_ context.Context, hotelID int64, in catalog.RoomInput) (domain.Room, error) {
	if f.createRoom == nil {
		f.unexpected("CreateRoom")
	}
	return f.createRoom(hotelID, in)
}

func (f *fakeCatalog) Room(context.Context, int64) (domain.Room, error) {
	f.unexpected("Room")
	return domain.Room{}, nil
}

func (f *fakeCatalog) Rooms(_ context.Context, hotelID int64) ([]domain.Room, error) {
	if f.rooms == nil {
		f.unexpected("Rooms")
	}
	return f.rooms(hotelID)
}

func (f *fakeCatalog) UpdateRoom(context.Context, int64, catalog.RoomInput) (domain.Room, error) {
	f.unexpected("UpdateRoom")
	return domain.Room{}, nil
}

// fakeRates returns what its fields say.
type fakeRates struct {
	t *testing.T

	setRates func(rt int64, first, last domain.Date, price int64) (int64, error)
	rates    func(rt int64, first, last domain.Date) ([]domain.Rate, error)
}

func (f *fakeRates) SetRates(_ context.Context, rt int64, first, last domain.Date, price int64) (int64, error) {
	if f.setRates == nil {
		f.t.Fatal("unexpected SetRates")
	}
	return f.setRates(rt, first, last, price)
}

func (f *fakeRates) Rates(_ context.Context, rt int64, first, last domain.Date) ([]domain.Rate, error) {
	if f.rates == nil {
		f.t.Fatal("unexpected Rates")
	}
	return f.rates(rt, first, last)
}

func TestListHotels_EmptyIsArray(t *testing.T) {
	h := newHarness(t)
	h.catalog.hotels = func() ([]domain.Hotel, error) { return nil, nil }
	rec := h.do(t, call{method: "GET", path: "/v1/hotels", admin: true})
	wantStatus(t, rec, http.StatusOK)
	if got := rec.Body.String(); got != `{"hotels":[]}` {
		t.Errorf("body = %s", got)
	}
}

func TestUpdateHotel_BelowReservedIs409(t *testing.T) {
	h := newHarness(t)
	h.catalog.updateHotel = func(id int64, in catalog.HotelInput) (domain.Hotel, error) {
		if id != 7 || in.OverbookingPct == nil || *in.OverbookingPct != 0 {
			t.Errorf("UpdateHotel(%d, %+v)", id, in)
		}
		return domain.Hotel{}, fmt.Errorf("update hotel: %w", domain.ErrBelowReserved)
	}
	rec := h.do(t, call{method: "PUT", path: "/v1/hotels/7", admin: true, body: `{"name":"Demo Inn","overbooking_pct":0}`})
	wantStatus(t, rec, http.StatusConflict)
	if d := decodeErr(t, rec); d.Code != "BELOW_RESERVED" {
		t.Errorf("code = %s, want BELOW_RESERVED", d.Code)
	}
}

func TestDeletes(t *testing.T) {
	h := newHarness(t)
	for _, path := range []string{"/v1/hotels/1", "/v1/room-types/2", "/v1/rooms/3"} {
		rec := h.do(t, call{method: "DELETE", path: path, admin: true})
		wantStatus(t, rec, http.StatusNoContent)
		if rec.Body.Len() != 0 {
			t.Errorf("%s: body %q, want none", path, rec.Body.String())
		}
	}
	if fmt.Sprint(h.catalog.deleted) != "[1 2 3]" {
		t.Errorf("deleted = %v", h.catalog.deleted)
	}

	h.catalog.deleteErr = fmt.Errorf("delete hotel: %w", domain.ErrNotFound)
	wantStatus(t, h.do(t, call{method: "DELETE", path: "/v1/hotels/9", admin: true}), http.StatusNotFound)
	// Admin only.
	wantStatus(t, h.do(t, call{method: "DELETE", path: "/v1/hotels/9"}), http.StatusUnauthorized)
}

func TestCreateRoom(t *testing.T) {
	h := newHarness(t)
	h.catalog.createRoom = func(hotelID int64, in catalog.RoomInput) (domain.Room, error) {
		if in.Number == "101" {
			return domain.Room{}, fmt.Errorf("create room: %w", domain.ErrConflict)
		}
		return domain.Room{
			ID: 5, HotelID: hotelID, RoomTypeID: in.RoomTypeID, Number: in.Number, Floor: in.Floor,
			Available: in.Available == nil || *in.Available,
		}, nil
	}
	rec := h.do(t, call{
		method: "POST", path: "/v1/hotels/7/rooms", admin: true,
		body: `{"room_type_id":42,"number":"102","floor":1,"available":false}`,
	})
	wantStatus(t, rec, http.StatusCreated)
	var resp roomResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.HotelID != 7 || resp.RoomTypeID != 42 || resp.Floor == nil || *resp.Floor != 1 || resp.Available {
		t.Errorf("response = %s", rec.Body.String())
	}

	rec = h.do(t, call{method: "POST", path: "/v1/hotels/7/rooms", admin: true, body: `{"room_type_id":42,"number":"101"}`})
	wantStatus(t, rec, http.StatusConflict)
	if d := decodeErr(t, rec); d.Code != "CONFLICT" {
		t.Errorf("code = %s, want CONFLICT", d.Code)
	}
}

func TestRates(t *testing.T) {
	h := newHarness(t)
	h.rates.setRates = func(rt int64, first, last domain.Date, price int64) (int64, error) {
		if rt != 42 || first.String() != "2027-01-01" || last.String() != "2027-01-03" || price != 900000 {
			t.Errorf("SetRates(%d, %s, %s, %d)", rt, first, last, price)
		}
		return 3, nil
	}
	rec := h.do(t, call{
		method: "PUT", path: "/v1/room-types/42/rates", admin: true,
		body: `{"from":"2027-01-01","to":"2027-01-03","price_paise":900000}`,
	})
	wantStatus(t, rec, http.StatusOK)
	var set setRatesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &set); err != nil || set.Written != 3 {
		t.Errorf("response = %s (%v)", rec.Body.String(), err)
	}

	rec = h.do(t, call{method: "PUT", path: "/v1/room-types/42/rates", admin: true, body: `{"from":"2027-01-01","to":"2027-01-03"}`})
	wantStatus(t, rec, http.StatusBadRequest)
	if d := decodeErr(t, rec); d.Field != "price_paise" {
		t.Errorf("field = %q, want price_paise", d.Field)
	}

	h.rates.rates = func(_ int64, first, _ domain.Date) ([]domain.Rate, error) {
		return []domain.Rate{{Date: first, PricePaise: 600000}, {Date: first.AddDays(1), PricePaise: 900000}}, nil
	}
	rec = h.do(t, call{method: "GET", path: "/v1/room-types/42/rates?from=2027-01-01&to=2027-01-02", admin: true})
	wantStatus(t, rec, http.StatusOK)
	var got ratesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || len(got.Rates) != 2 || got.Rates[1].PricePaise != 900000 {
		t.Errorf("response = %s (%v)", rec.Body.String(), err)
	}
}
