// Package notify sends guests their booking messages (F20, IMPLEMENTATION_PLAN.md
// §7) through notification-system-go. Messages are never sent from a request:
// booking queues a row in the notifications table, in the transaction that
// made the change, with the payload frozen (N8); the reminders job sends it
// with a Notifier.
//
// Notifiers: HTTP (notification-system-go's SDK, the only importer of it),
// Log (the default; development) and Recording (tests).
package notify

import (
	"context"
	"errors"

	"github.com/google/uuid"
)

// ErrPermanent marks a send that retrying can't fix (a 4xx other than 429:
// bad template data, an unknown kind). The reminders job marks it FAILED at
// once; any other error is retried with backoff.
var ErrPermanent = errors.New("notify: permanent failure")

// Message is one send. ID is the notifications row's ID and the idempotency
// key at notification-system-go, so a retry never sends twice.
type Message struct {
	ID   uuid.UUID
	Kind string
	Payload
}

// Notifier delivers a message and returns the provider's ID for it. It is one
// of the interfaces declared by its implementations (§16.3): the notifier is
// chosen at run time (NOTIFIER).
type Notifier interface {
	Send(ctx context.Context, m Message) (externalID string, err error)
}
