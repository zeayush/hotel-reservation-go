package notify

import (
	"context"
	"log/slog"
	"sort"

	"github.com/zeayush/hotel-reservation-go/internal/platform/logging"
)

// Log writes each message to the log instead of sending it: the default
// notifier (NOTIFIER=log), for development without notification-system-go.
// Email and phone are masked (§16.10).
type Log struct {
	log *slog.Logger
}

// NewLog returns a Log notifier.
func NewLog(log *slog.Logger) *Log { return &Log{log: log} }

// Send implements Notifier.
func (l *Log) Send(ctx context.Context, m Message) (string, error) {
	keys := make([]string, 0, len(m.Data))
	for k := range m.Data {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	l.log.InfoContext(ctx, "notification (log notifier)",
		slog.String("kind", m.Kind), slog.String("id", m.ID.String()),
		slog.String("user_id", m.To.UserID), logging.Email(m.To.Email), logging.Phone(m.To.Phone),
		slog.Any("data_keys", keys))
	return "log:" + m.ID.String(), nil
}

var _ Notifier = (*Log)(nil)
