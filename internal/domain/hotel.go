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
	CreatedAt   time.Time
}

// Location loads the hotel's timezone. Hotels are validated on creation, so an
// error here means the binary lacks timezone data (cmd/* imports time/tzdata).
func (h Hotel) Location() (*time.Location, error) {
	return time.LoadLocation(h.Timezone)
}

// RoomType is a kind of room with a nightly price and a refund policy.
type RoomType struct {
	ID         int64
	HotelID    int64
	Name       string
	PricePaise int64
	// RefundPolicy is the policy spec, e.g. {"name":"tiered","params":{...}}.
	// The refund package parses it (Day 5).
	RefundPolicy json.RawMessage
	CreatedAt    time.Time
}

// Slot is one (room type, night) row of inventory: the unit the system books
// and locks.
type Slot struct {
	RoomTypeID     int64
	Date           Date
	TotalInventory int
	TotalReserved  int
	// Version increases with every change; the conditional update compares it
	// (layer 2, PLAN.md §0).
	Version int64
}

// Available returns the rooms still free on this night.
func (s Slot) Available() int { return s.TotalInventory - s.TotalReserved }

// Stay limits (PLAN.md §5 step 1 and the reservations CHECK constraints).
const (
	MaxNights = 30
	MinRooms  = 1
	MaxRooms  = 10
)
