package notify

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/zeayush/notification-system-go/pkg/client"
)

// httpTimeout bounds one send; the reminders job retries.
const httpTimeout = 5 * time.Second

// HTTP sends through notification-system-go (NOTIFIER=http). This is the only
// file that imports its SDK (F20; depguard enforces it).
type HTTP struct {
	c *client.Client
}

// NewHTTP returns a notifier for the service at baseURL (NOTIFY_BASE_URL).
func NewHTTP(baseURL, apiKey string) (*HTTP, error) {
	c, err := client.New(baseURL, apiKey, client.WithTimeout(httpTimeout), client.WithUserAgent("hotel-reservation-go"))
	if err != nil {
		return nil, fmt.Errorf("notify: %w", err)
	}
	return &HTTP{c: c}, nil
}

// Send implements Notifier. The SDK doesn't retry by itself; the reminders
// job does, with the same idempotency key, as the SDK recommends.
func (h *HTTP) Send(ctx context.Context, m Message) (string, error) {
	res, err := h.c.Send(ctx, client.Notification{
		IdempotencyKey: m.ID.String(),
		Kind:           m.Kind,
		To: client.Recipient{
			UserID: m.To.UserID,
			Name:   m.To.Name,
			Email:  m.To.Email,
			Phone:  m.To.Phone,
		},
		Data: m.Data,
	})
	switch {
	case errors.Is(err, client.ErrPermanent):
		return "", fmt.Errorf("%w: %w", ErrPermanent, err)
	case err != nil:
		return "", fmt.Errorf("notify %s %s: %w", m.Kind, m.ID, err)
	}
	return res.ID, nil
}

var _ Notifier = (*HTTP)(nil)
