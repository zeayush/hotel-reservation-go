package booking

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/notify"
)

// queue freezes p (N8) and queues it in tx, due at at (F20). entry is set for
// messages about a waitlist entry, so each entry's offer is queued once.
func (s *Service) queue(ctx context.Context, tx Tx, r domain.Reservation, entry uuid.UUID, kind string, at time.Time, p notify.Payload) error {
	raw, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("freeze %s payload: %w", kind, err)
	}
	return tx.QueueNotification(ctx, domain.Notification{
		ID: s.ids.New(), ReservationID: r.ID, WaitlistEntryID: entry, Kind: kind, SendAt: at, Payload: raw,
	})
}

// queueHeld queues the messages of a new hold: booking_held, or waitlist_offer
// for an offer's hold (§6.6), now; and the payment reminder before the hold
// ends, unless the hold is too short to need one or HoldReminderLead is 0.
func (s *Service) queueHeld(ctx context.Context, tx Tx, r domain.Reservation, hotelName string) error {
	now, link := s.clock.Now(), notify.Link(s.cfg.PublicURL, r)
	var err error
	if r.Source == domain.SourceWaitlist {
		err = s.queue(ctx, tx, r, r.WaitlistEntryID, domain.KindWaitlistOffer, now, notify.WaitlistOffer(r, hotelName, link))
	} else {
		err = s.queue(ctx, tx, r, uuid.Nil, domain.KindBookingHeld, now, notify.BookingHeld(r, hotelName, link))
	}
	if err != nil {
		return err
	}
	if at := r.HoldExpiresAt.Add(-s.cfg.HoldReminderLead); s.cfg.HoldReminderLead > 0 && at.After(now) {
		return s.queue(ctx, tx, r, uuid.Nil, domain.KindHoldExpiring, at, notify.HoldExpiring(r, link))
	}
	return nil
}

// queuePaid queues booking_confirmed now and checkin_reminder a lead before
// check-in, unless that time has passed (a last-minute booking, §17) or
// CheckinReminderLead is 0.
func (s *Service) queuePaid(ctx context.Context, tx Tx, r domain.Reservation, rt domain.RoomType, hotel domain.Hotel) error {
	now := s.clock.Now()
	if err := s.queue(ctx, tx, r, uuid.Nil, domain.KindBookingConfirmed, now,
		notify.BookingConfirmed(r, hotel.Name, rt.Name)); err != nil {
		return err
	}
	loc, err := hotel.Location()
	if err != nil {
		return fmt.Errorf("hotel %d timezone: %w", hotel.ID, err)
	}
	if at := hotel.CheckinTime.At(r.CheckIn, loc).Add(-s.cfg.CheckinReminderLead); s.cfg.CheckinReminderLead > 0 && at.After(now) {
		return s.queue(ctx, tx, r, uuid.Nil, domain.KindCheckinReminder, at,
			notify.CheckinReminder(r, hotel.Name, hotel.CheckinTime))
	}
	return nil
}

// endOffer moves r's waitlist entry, if it has one, on with r (§6.6).
func endOffer(ctx context.Context, tx Tx, r domain.Reservation, to domain.WaitlistStatus) error {
	if r.Source != domain.SourceWaitlist {
		return nil
	}
	return tx.EndOffer(ctx, r.WaitlistEntryID, to)
}
