package booking

import (
	"crypto/sha256"
	"encoding/json"
	"net/mail"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

// Request limits.
const (
	MaxIdempotencyKeyLen = 128
	MaxGuestIDLen        = 128
	MaxGuestNameLen      = 200
	MaxEmailLen          = 254
)

// waitlistKeyPrefix is the promoter's idempotency-key namespace (§6.6).
const waitlistKeyPrefix = "waitlist:"

// WaitlistKey is the idempotency key the promoter uses for an entry's hold, so
// a repeated promotion replays instead of holding twice (§6.6, N6).
func WaitlistKey(entryID uuid.UUID) string { return waitlistKeyPrefix + entryID.String() }

// HoldRequest asks for a hold on Rooms rooms of one room type for the nights
// [CheckIn, CheckOut).
type HoldRequest struct {
	RoomTypeID     int64
	CheckIn        domain.Date
	CheckOut       domain.Date
	Rooms          int
	GuestID        string // X-User-ID: scopes the idempotency key
	Guest          domain.Guest
	IdempotencyKey string

	// Set by the server, never by a client.
	HoldTTL         time.Duration // 0 = the configured default
	Source          string        // "" or domain.SourceDirect | domain.SourceWaitlist
	WaitlistEntryID uuid.UUID     // set iff Source is waitlist (N6)
}

// normalized trims the free-text fields, so " Asha " and "Asha" are one
// request, and fills Source.
func (r HoldRequest) normalized() HoldRequest {
	r.GuestID = strings.TrimSpace(r.GuestID)
	r.IdempotencyKey = strings.TrimSpace(r.IdempotencyKey)
	r.Guest.Name = strings.TrimSpace(r.Guest.Name)
	r.Guest.Email = strings.TrimSpace(r.Guest.Email)
	r.Guest.Phone = strings.TrimSpace(r.Guest.Phone)
	if r.Source == "" {
		r.Source = domain.SourceDirect
	}
	return r
}

// e164 is "+", a non-zero digit, then 7 to 14 more digits.
var e164 = regexp.MustCompile(`^\+[1-9][0-9]{7,14}$`)

// Validate checks r against IMPLEMENTATION_PLAN.md §6.1 step 1. today is the current date in
// the HOTEL's timezone: a guest in UTC booking an IST hotel at 23:30 UTC is
// already on the hotel's next day. Call it on a normalized request.
func (r HoldRequest) Validate(today domain.Date) error {
	if err := r.validateStay(today); err != nil {
		return err
	}
	if err := r.validateGuest(); err != nil {
		return err
	}
	return r.validateKey()
}

// CheckStayAndGuest normalizes r and checks its stay and guest as a hold
// would, without the idempotency key: what joining the waitlist needs (§6.6).
func (r HoldRequest) CheckStayAndGuest(today domain.Date) (HoldRequest, error) {
	r = r.normalized()
	if err := r.validateStay(today); err != nil {
		return HoldRequest{}, err
	}
	if err := r.validateGuest(); err != nil {
		return HoldRequest{}, err
	}
	return r, nil
}

func (r HoldRequest) validateStay(today domain.Date) error {
	switch {
	case r.RoomTypeID <= 0:
		return domain.Invalid("room_type_id", "must be a positive integer")
	case r.CheckIn.IsZero():
		return domain.Invalid("check_in", "is required")
	case r.CheckOut.IsZero():
		return domain.Invalid("check_out", "is required")
	case r.CheckIn.Before(today):
		return domain.Invalid("check_in", "%s is in the past (today is %s at the hotel)", r.CheckIn, today)
	case !r.CheckOut.After(r.CheckIn):
		return domain.Invalid("check_out", "must be after check_in")
	case r.CheckIn.DaysUntil(r.CheckOut) > domain.MaxNights:
		return domain.Invalid("check_out", "at most %d nights", domain.MaxNights)
	case r.Rooms < domain.MinRooms || r.Rooms > domain.MaxRooms:
		return domain.Invalid("rooms", "want %d..%d, got %d", domain.MinRooms, domain.MaxRooms, r.Rooms)
	}
	return nil
}

func (r HoldRequest) validateGuest() error {
	switch {
	case r.GuestID == "":
		return domain.Invalid("X-User-ID", "is required")
	case len(r.GuestID) > MaxGuestIDLen || !printable(r.GuestID):
		return domain.Invalid("X-User-ID", "at most %d printable characters", MaxGuestIDLen)
	case r.Guest.Name == "":
		return domain.Invalid("guest.name", "is required")
	case len(r.Guest.Name) > MaxGuestNameLen:
		return domain.Invalid("guest.name", "at most %d bytes", MaxGuestNameLen)
	}
	if e := r.Guest.Email; e != "" {
		addr, err := mail.ParseAddress(e)
		if err != nil || addr.Address != e || len(e) > MaxEmailLen {
			return domain.Invalid("guest.email", "not a plain email address")
		}
	}
	if p := r.Guest.Phone; p != "" && !e164.MatchString(p) {
		return domain.Invalid("guest.phone", "want E.164, e.g. +919999999999")
	}
	return nil
}

func (r HoldRequest) validateKey() error {
	k := r.IdempotencyKey
	switch {
	case k == "":
		return domain.Invalid("Idempotency-Key", "is required")
	case len(k) > MaxIdempotencyKeyLen || !printable(k):
		return domain.Invalid("Idempotency-Key", "at most %d printable characters", MaxIdempotencyKeyLen)
	}
	switch r.Source {
	case domain.SourceDirect:
		if r.WaitlistEntryID != uuid.Nil {
			return domain.Invalid("source", "a direct hold has no waitlist entry")
		}
		if strings.HasPrefix(k, waitlistKeyPrefix) {
			// The promoter's namespace (§6.6): a guest mustn't collide with it.
			return domain.Invalid("Idempotency-Key", "must not start with %q", waitlistKeyPrefix)
		}
	case domain.SourceWaitlist:
		if r.WaitlistEntryID == uuid.Nil || k != WaitlistKey(r.WaitlistEntryID) {
			return domain.Invalid("source", "a waitlist hold needs its entry and key %q", waitlistKeyPrefix+"<entry>")
		}
	default:
		return domain.Invalid("source", "unknown source %q", r.Source)
	}
	return nil
}

func printable(s string) bool {
	for _, c := range s {
		if c > unicode.MaxASCII || !unicode.IsPrint(c) {
			return false
		}
	}
	return true
}

// hashedRequest is what Hash covers: only fields the client sent, in a fixed
// order (a struct, never a map). Server-side values (HoldTTL, defaults) are
// left out, or a config change would turn a replay into a mismatch. GuestID
// and the key are left out because they select the row being compared.
type hashedRequest struct {
	RoomTypeID int64       `json:"room_type_id"`
	CheckIn    domain.Date `json:"check_in"`
	CheckOut   domain.Date `json:"check_out"`
	Rooms      int         `json:"rooms"`
	GuestName  string      `json:"guest_name"`
	GuestEmail string      `json:"guest_email"`
	GuestPhone string      `json:"guest_phone"`
}

// Hash is sha256 over the canonical JSON of the guest-supplied fields. Two
// requests with the same key and equal hashes are one request; different
// hashes are IDEMPOTENCY_MISMATCH. Call it on a normalized request.
func (r HoldRequest) Hash() []byte {
	b, err := json.Marshal(hashedRequest{
		RoomTypeID: r.RoomTypeID,
		CheckIn:    r.CheckIn,
		CheckOut:   r.CheckOut,
		Rooms:      r.Rooms,
		GuestName:  r.Guest.Name,
		GuestEmail: r.Guest.Email,
		GuestPhone: r.Guest.Phone,
	})
	if err != nil {
		panic("booking: marshal hashed request: " + err.Error()) // only plain fields: unreachable
	}
	sum := sha256.Sum256(b)
	return sum[:]
}
