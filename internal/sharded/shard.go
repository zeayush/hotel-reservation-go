// Package sharded puts one full set of services per shard behind the
// handlers' ports (IMPLEMENTATION_PLAN.md §9). Each shard's services are wired
// exactly as with one database and never see another shard; this package
// routes each call by the ID it carries, and merges the cross-shard reads.
// With one shard every call goes straight through.
package sharded

import (
	"context"
	"log/slog"
	"time"

	"github.com/zeayush/hotel-reservation-go/internal/booking"
	"github.com/zeayush/hotel-reservation-go/internal/catalog"
	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/inventory"
	"github.com/zeayush/hotel-reservation-go/internal/lock"
	"github.com/zeayush/hotel-reservation-go/internal/notify"
	"github.com/zeayush/hotel-reservation-go/internal/payment"
	"github.com/zeayush/hotel-reservation-go/internal/platform/clock"
	"github.com/zeayush/hotel-reservation-go/internal/platform/ids"
	"github.com/zeayush/hotel-reservation-go/internal/platform/logging"
	"github.com/zeayush/hotel-reservation-go/internal/rates"
	"github.com/zeayush/hotel-reservation-go/internal/refund"
	"github.com/zeayush/hotel-reservation-go/internal/reminders"
	"github.com/zeayush/hotel-reservation-go/internal/store/postgres"
	"github.com/zeayush/hotel-reservation-go/internal/waitlist"
)

// Common is what every shard shares (§9): the lock, the payment provider,
// the refund policies, the notifier and the inventory cache.
type Common struct {
	Clock      clock.Clock
	IDs        ids.Gen // stamped with each shard's index; default ids.V7
	Locker     lock.Locker
	Payments   payment.Provider
	Policies   *refund.Registry
	Notifier   notify.Notifier
	Cache      inventory.SlotCache // nil: no cache
	Booking    booking.Config
	OfferTTL   time.Duration
	WindowDays int
	Log        *slog.Logger
}

// Shard is one shard's store and services.
type Shard struct {
	Index     int
	Store     *postgres.Store
	Catalog   *catalog.Service
	Rates     *rates.Service
	Inventory *inventory.Service
	Booking   *booking.Service
	Waitlist  *waitlist.Service
	Reminders *reminders.Job
}

// NewShard wires shard k of n on store. A release or a grown slot promotes
// this shard's own waitlist: the stay and the entries live on the same shard.
func NewShard(k, n int, store *postgres.Store, c Common) *Shard {
	if c.IDs == nil {
		c.IDs = ids.V7{}
	}
	if c.Clock == nil {
		c.Clock = clock.Real{}
	}
	log := c.Log.With(slog.Int("shard", k))
	gen := ids.Sharded{Gen: c.IDs, Shard: k, N: n}
	sh := &Shard{Index: k, Store: store}

	invOpts := []inventory.Option{
		inventory.WithOnGrow(func(ctx context.Context, rt int64, from, to domain.Date) {
			if _, err := sh.Waitlist.Promote(ctx, rt, from, to); err != nil {
				log.WarnContext(ctx, "promoter after slot grew failed; the waitlist job will retry", logging.Err(err))
			}
		}),
	}
	if c.Cache != nil {
		invOpts = append(invOpts, inventory.WithCache(c.Cache, log))
	}
	sh.Catalog = catalog.New(store, c.Clock, c.Policies)
	sh.Rates = rates.New(store)
	sh.Inventory = inventory.New(store, c.Clock, c.WindowDays, invOpts...)
	sh.Booking = booking.New(booking.Deps{
		Store:     BookingStore{store},
		Locker:    c.Locker,
		Payments:  c.Payments,
		Policies:  c.Policies,
		Clock:     c.Clock,
		IDs:       gen,
		Config:    c.Booking,
		Log:       log,
		OnRelease: func(ctx context.Context, r domain.Reservation) { sh.Waitlist.AfterRelease(ctx, r) },
	})
	sh.Waitlist = waitlist.New(waitlist.Deps{
		Store:    WaitlistStore{store},
		Booking:  sh.Booking,
		Clock:    c.Clock,
		IDs:      gen,
		OfferTTL: c.OfferTTL,
		Log:      log,
	})
	sh.Reminders = reminders.New(store, c.Notifier, c.Clock, log)
	return sh
}

// BookingStore adapts *postgres.Store to booking.Store. Go can't pass a
// func(booking.Tx) where func(*postgres.Tx) is expected, so WithTx is
// wrapped; every other method is promoted.
type BookingStore struct{ *postgres.Store }

// WithTx implements booking.Store.
func (s BookingStore) WithTx(ctx context.Context, fn func(booking.Tx) error) error {
	return s.Store.WithTx(ctx, func(tx *postgres.Tx) error { return fn(tx) })
}

// WaitlistStore adapts *postgres.Store to waitlist.Store, as BookingStore
// does.
type WaitlistStore struct{ *postgres.Store }

// WithTx implements waitlist.Store.
func (s WaitlistStore) WithTx(ctx context.Context, fn func(waitlist.Tx) error) error {
	return s.Store.WithTx(ctx, func(tx *postgres.Tx) error { return fn(tx) })
}
