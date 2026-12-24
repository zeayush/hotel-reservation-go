package domain

import (
	"encoding/json"
	"time"
)

// Hotel is a property. Its timezone decides what "today" is for a booking and
// when check-in opens.
type Hotel struct {
	ID          int64
	Name        string
	Timezone    string // IANA, e.g. Asia/Kolkata
	CheckinTime TimeOfDay
	// OverbookingPct is how many percent more reservations than rooms a night
	// may take (the book's 10%).
	OverbookingPct int
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// Location loads the hotel's timezone. Hotels are validated on creation, so an
// error here means the binary lacks timezone data (cmd/* imports time/tzdata).
func (h Hotel) Location() (*time.Location, error) {
	return time.LoadLocation(h.Timezone)
}

// RoomType is a kind of room with a base nightly price and a refund policy.
// Reservations are made against a room type, never a specific room.
type RoomType struct {
	ID      int64
	HotelID int64
	Name    string
	// PricePaise is the base rate: what a night costs when it has no rate of
	// its own.
	PricePaise int64
	// RefundPolicy is the policy spec, e.g. {"name":"tiered","params":{...}}.
	RefundPolicy json.RawMessage
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// Room is a physical room (the book's room table). Available is false while
// it is under maintenance.
type Room struct {
	ID         int64
	HotelID    int64
	RoomTypeID int64
	Number     string
	Floor      *int // nil: not recorded
	Available  bool
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// Rate is the price of one night of a room type: its own rate, or the room
// type's base price.
type Rate struct {
	Date       Date
	PricePaise int64
}

// Slot is one (room type, night) row of inventory: the unit the system books
// and locks.
type Slot struct {
	HotelID        int64
	RoomTypeID     int64
	Date           Date
	TotalInventory int
	TotalReserved  int
	OverbookingPct int
	// Version increases with every change; the conditional update compares it.
	Version int64
}

// Capacity is how many rooms a night may have reserved: the inventory plus
// the overbooking allowance, rounded down. 1 room at 10% is 1; 10 rooms at 10%
// is 11. It matches the reserved_bounds CHECK constraint exactly.
func Capacity(inventory, overbookingPct int) int {
	return inventory * (100 + overbookingPct) / 100
}

// Capacity returns the slot's capacity.
func (s Slot) Capacity() int { return Capacity(s.TotalInventory, s.OverbookingPct) }

// Available returns the rooms still free on this night, overbooking included.
func (s Slot) Available() int { return s.Capacity() - s.TotalReserved }

// Limits.
const (
	MaxNights = 30
	MinRooms  = 1
	MaxRooms  = 10

	MaxOverbookingPct     = 100
	DefaultOverbookingPct = 10 // the book's figure
)
