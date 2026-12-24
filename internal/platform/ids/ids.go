// Package ids generates identifiers.
//
// Reservation, refund and notification IDs are UUIDv7: time-ordered, so
// ORDER BY id is roughly creation order and inserts append to the B-tree
// instead of splitting random pages.
package ids

import (
	"encoding/binary"
	"sync/atomic"

	"github.com/google/uuid"
)

// Gen generates unique IDs.
type Gen interface {
	New() uuid.UUID
}

// V7 generates UUIDv7s.
type V7 struct{}

// New returns a new UUIDv7. It panics only if the system's random source fails.
func (V7) New() uuid.UUID { return uuid.Must(uuid.NewV7()) }

// Seq generates 00000000-0000-7000-8000-000000000001, …-000000000002, … for
// readable test output. The zero value is ready to use and safe for concurrent
// use.
type Seq struct {
	n atomic.Uint64
}

// New returns the next ID in the sequence.
func (s *Seq) New() uuid.UUID {
	var u uuid.UUID
	binary.BigEndian.PutUint64(u[8:], s.n.Add(1))
	u[6] = 0x70  // version 7
	u[8] |= 0x80 // RFC 4122 variant
	return u
}
