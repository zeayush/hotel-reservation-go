// Package waitlist is the curriculum's waitlist (F19, IMPLEMENTATION_PLAN.md
// §6.6): guests queue for a sold-out stay, and when rooms are freed the
// promoter offers them, oldest first, as holds they have WAITLIST_OFFER_TTL to
// pay. The offer and its hold commit together (N6), in booking's hold
// transaction.
package waitlist

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/zeayush/hotel-reservation-go/internal/booking"
	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/notify"
	"github.com/zeayush/hotel-reservation-go/internal/platform/clock"
	"github.com/zeayush/hotel-reservation-go/internal/platform/ids"
	"github.com/zeayush/hotel-reservation-go/internal/platform/logging"
)

// DefaultOfferTTL is WAITLIST_OFFER_TTL's default: how long an offered guest
// has to pay.
const DefaultOfferTTL = 30 * time.Minute

// promoteBatch is how many waiting entries one promoter pass considers.
const promoteBatch = 50

// leaveAttempts bounds the re-read loop of Leave.
const leaveAttempts = 3

// Deps are the Service's collaborators. Store and Booking are required.
type Deps struct {
	Store    Store
	Booking  Booking
	Clock    clock.Clock   // default clock.Real
	IDs      ids.Gen       // default ids.V7
	OfferTTL time.Duration // default DefaultOfferTTL
	Log      *slog.Logger  // default discards
}

// Service runs the waitlist.
type Service struct {
	store    Store
	booking  Booking
	clock    clock.Clock
	ids      ids.Gen
	offerTTL time.Duration
	log      *slog.Logger
}

// New returns a Service. It panics on a missing dependency: a wiring bug.
func New(d Deps) *Service {
	if d.Store == nil || d.Booking == nil {
		panic("waitlist.New: missing dependency")
	}
	if d.Clock == nil {
		d.Clock = clock.Real{}
	}
	if d.IDs == nil {
		d.IDs = ids.V7{}
	}
	if d.OfferTTL <= 0 {
		d.OfferTTL = DefaultOfferTTL
	}
	if d.Log == nil {
		d.Log = slog.New(slog.DiscardHandler)
	}
	return &Service{store: d.Store, booking: d.Booking, clock: d.Clock, ids: d.IDs, offerTTL: d.OfferTTL, log: d.Log}
}

// JoinRequest is POST /v1/waitlist.
type JoinRequest struct {
	RoomTypeID int64
	CheckIn    domain.Date
	CheckOut   domain.Date
	Rooms      int
	GuestID    string
	Guest      domain.Guest
}

// JoinResult is the guest's entry. Existing is true when the guest already
// had a live entry for the stay: it is returned, not duplicated.
type JoinResult struct {
	Entry    domain.WaitlistEntry
	Existing bool
}

var errExists = errors.New("waitlist: live entry exists")

// Join queues the guest for a sold-out stay (§6.6). A stay with room is
// domain.ErrAvailableBookDirectly; one with a night that has no slot is
// domain.ErrNotBookable.
func (s *Service) Join(ctx context.Context, in JoinRequest) (JoinResult, error) {
	rt, hotel, err := s.store.RoomType(ctx, in.RoomTypeID)
	if err != nil {
		return JoinResult{}, fmt.Errorf("join waitlist: room type %d: %w", in.RoomTypeID, err)
	}
	loc, err := hotel.Location()
	if err != nil {
		return JoinResult{}, fmt.Errorf("join waitlist: hotel %d timezone: %w", hotel.ID, err)
	}
	req, err := booking.HoldRequest{
		RoomTypeID: in.RoomTypeID, CheckIn: in.CheckIn, CheckOut: in.CheckOut, Rooms: in.Rooms,
		GuestID: in.GuestID, Guest: in.Guest,
	}.CheckStayAndGuest(domain.DateOf(s.clock.Now(), loc))
	if err != nil {
		return JoinResult{}, err
	}
	if res, ok, err := s.existing(ctx, req); ok || err != nil {
		return res, err
	}
	if err := s.checkSoldOut(ctx, req); err != nil {
		return JoinResult{}, err
	}

	e := domain.WaitlistEntry{
		ID: s.ids.New(), HotelID: rt.HotelID, RoomTypeID: rt.ID, CheckIn: req.CheckIn, CheckOut: req.CheckOut,
		Rooms: req.Rooms, GuestID: req.GuestID, Guest: req.Guest, Status: domain.WaitlistWaiting,
	}
	var got domain.WaitlistEntry
	err = s.store.WithTx(ctx, func(tx Tx) error {
		stored, inserted, err := tx.InsertWaitlistEntry(ctx, e)
		if err != nil {
			return err
		}
		if !inserted {
			return errExists // joined concurrently
		}
		got = stored
		raw, err := json.Marshal(notify.WaitlistJoined(stored, hotel.Name))
		if err != nil {
			return err
		}
		return tx.QueueNotification(ctx, domain.Notification{
			ID: s.ids.New(), WaitlistEntryID: stored.ID, Kind: domain.KindWaitlistJoined,
			SendAt: s.clock.Now(), Payload: raw,
		})
	})
	switch {
	case errors.Is(err, errExists):
		if res, ok, err := s.existing(ctx, req); ok || err != nil {
			return res, err
		}
		return JoinResult{}, fmt.Errorf("join waitlist: entry vanished: %w", domain.ErrConflict)
	case err != nil:
		return JoinResult{}, fmt.Errorf("join waitlist: %w", err)
	}
	return JoinResult{Entry: got}, nil
}

func (s *Service) existing(ctx context.Context, req booking.HoldRequest) (JoinResult, bool, error) {
	e, err := s.store.ActiveWaitlistEntry(ctx, req.GuestID, req.RoomTypeID, req.CheckIn, req.CheckOut)
	switch {
	case errors.Is(err, domain.ErrNotFound):
		return JoinResult{}, false, nil
	case err != nil:
		return JoinResult{}, false, fmt.Errorf("join waitlist: %w", err)
	}
	return JoinResult{Entry: e, Existing: true}, true, nil
}

// checkSoldOut is nil only if some night of the stay can't take the rooms.
// It reads a snapshot: a room freed a moment later is the promoter's to offer.
func (s *Service) checkSoldOut(ctx context.Context, req booking.HoldRequest) error {
	slots, err := s.store.SlotsForRoomType(ctx, req.RoomTypeID, req.CheckIn, req.CheckOut)
	if err != nil {
		return fmt.Errorf("join waitlist: %w", err)
	}
	if len(slots) != req.CheckIn.DaysUntil(req.CheckOut) {
		return fmt.Errorf("join waitlist: %w", domain.ErrNotBookable)
	}
	for _, sl := range slots {
		if sl.Available() < req.Rooms {
			return nil
		}
	}
	return fmt.Errorf("join waitlist: %w", domain.ErrAvailableBookDirectly)
}

// Get returns one of the guest's entries; another guest's is
// domain.ErrNotFound.
func (s *Service) Get(ctx context.Context, guestID string, id uuid.UUID) (domain.WaitlistEntry, error) {
	e, err := s.store.WaitlistEntry(ctx, id)
	if err != nil {
		return domain.WaitlistEntry{}, err
	}
	if e.GuestID != guestID {
		return domain.WaitlistEntry{}, fmt.Errorf("waitlist entry %s: %w", id, domain.ErrNotFound)
	}
	return e, nil
}

// Leave is DELETE /v1/waitlist/{id}: WAITING → CANCELED; an OFFERED entry's
// hold is canceled, which cancels the entry with it (§6.6). An ended entry is
// returned as it is.
func (s *Service) Leave(ctx context.Context, guestID string, id uuid.UUID) (domain.WaitlistEntry, error) {
	for range leaveAttempts {
		e, err := s.Get(ctx, guestID, id)
		if err != nil {
			return domain.WaitlistEntry{}, err
		}
		switch e.Status {
		case domain.WaitlistWaiting:
			got, ok, err := s.store.LeaveWaiting(ctx, id)
			if err != nil || ok {
				return got, err
			}
		case domain.WaitlistOffered:
			if _, err := s.booking.Cancel(ctx, e.GuestID, e.OfferedReservationID); err != nil {
				return domain.WaitlistEntry{}, fmt.Errorf("leave waitlist %s: cancel its hold: %w", id, err)
			}
		case domain.WaitlistFulfilled, domain.WaitlistExpired, domain.WaitlistCanceled:
			return e, nil
		}
	}
	return domain.WaitlistEntry{}, fmt.Errorf("leave waitlist %s: %w", id, domain.ErrConflict)
}

// Promote offers the freed nights [from, to) of room type rt to the WAITING
// entries that overlap them, oldest first (§6.6). Each offer is a hold;
// SOLD_OUT moves on to the next entry (first-fit), so a long stay doesn't
// block a short one behind it. It returns how many offers it made.
func (s *Service) Promote(ctx context.Context, rt int64, from, to domain.Date) (int, error) {
	entries, err := s.store.WaitingEntries(ctx, rt, from, to, promoteBatch)
	if err != nil || len(entries) == 0 {
		return 0, err
	}
	_, hotel, err := s.store.RoomType(ctx, rt)
	if errors.Is(err, domain.ErrNotFound) {
		return 0, nil // deleted: nothing can be held; the entries stay as they are
	}
	if err != nil {
		return 0, fmt.Errorf("promote room type %d: %w", rt, err)
	}
	loc, err := hotel.Location()
	if err != nil {
		return 0, fmt.Errorf("promote room type %d: %w", rt, err)
	}
	today := domain.DateOf(s.clock.Now(), loc)

	offered := 0
	for _, e := range entries {
		if e.CheckIn.Before(today) {
			if err := s.store.ExpireWaiting(ctx, e.ID); err != nil {
				return offered, err
			}
			continue
		}
		_, err := s.booking.Hold(ctx, booking.HoldRequest{
			RoomTypeID: e.RoomTypeID, CheckIn: e.CheckIn, CheckOut: e.CheckOut, Rooms: e.Rooms,
			GuestID: e.GuestID, Guest: e.Guest,
			IdempotencyKey:  booking.WaitlistKey(e.ID),
			HoldTTL:         s.offerTTL,
			Source:          domain.SourceWaitlist,
			WaitlistEntryID: e.ID,
		})
		var ve *domain.ValidationError
		switch {
		case err == nil:
			offered++
			s.log.InfoContext(ctx, "waitlist offer made", slog.String("entry_id", e.ID.String()))
		case errors.Is(err, domain.ErrSoldOut), errors.Is(err, domain.ErrNotBookable),
			errors.Is(err, domain.ErrSlotBusy), errors.Is(err, domain.ErrWaitlistEntryNotWaiting):
			// Doesn't fit, or busy, or taken by a concurrent pass: the next one.
		case errors.As(err, &ve):
			s.log.WarnContext(ctx, "waitlist entry can't be held; skipped",
				slog.String("entry_id", e.ID.String()), logging.Err(err))
		default:
			return offered, fmt.Errorf("promote entry %s: %w", e.ID, err)
		}
	}
	return offered, nil
}

// AfterRelease is booking's OnRelease: the promoter for the nights a
// reservation gave back. Errors are logged, never returned to the guest who
// freed the rooms (§6.6); the job retries.
func (s *Service) AfterRelease(ctx context.Context, r domain.Reservation) {
	if _, err := s.Promote(ctx, r.RoomTypeID, r.CheckIn, r.CheckOut); err != nil {
		s.log.WarnContext(ctx, "promoter after release failed; the waitlist job will retry",
			slog.String(logging.KeyReservationID, r.ID.String()), logging.Err(err))
	}
}

// PromoteAll is the waitlist job's safety-net pass (§7): every room type with
// WAITING entries, over the span of their stays.
func (s *Service) PromoteAll(ctx context.Context) (int, error) {
	demand, err := s.store.WaitlistDemand(ctx)
	if err != nil {
		return 0, fmt.Errorf("waitlist pass: %w", err)
	}
	total := 0
	for _, d := range demand {
		n, err := s.Promote(ctx, d.RoomTypeID, d.From, d.To)
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}
