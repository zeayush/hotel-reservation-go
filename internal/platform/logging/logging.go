// Package logging builds the process logger and owns the attribute keys and the
// PII masking every package uses. The logger is injected; nothing here is global.
package logging

import (
	"io"
	"log/slog"
	"strings"
)

// Attribute keys. Use these constants, never string literals, so dashboards and
// grep don't drift.
const (
	KeyRequestID     = "request_id"
	KeyReservationID = "reservation_id"
	KeyRoomTypeID    = "room_type_id"
	KeyHotelID       = "hotel_id"
	KeyStrategy      = "strategy"
	KeyLockToken     = "lock_token"
	KeyReplica       = "replica"
	KeyError         = "err"
)

// Formats accepted by New.
const (
	FormatJSON = "json"
	FormatText = "text"
)

// New returns a logger writing to w in the given format ("json" for compose,
// "text" for a terminal). An unknown format falls back to JSON; config
// validation rejects it before New is called.
func New(w io.Writer, format string, level slog.Level) *slog.Logger {
	opts := &slog.HandlerOptions{Level: level}
	if format == FormatText {
		return slog.New(slog.NewTextHandler(w, opts))
	}
	return slog.New(slog.NewJSONHandler(w, opts))
}

// Err returns the attribute for an error under KeyError.
func Err(err error) slog.Attr {
	if err == nil {
		return slog.String(KeyError, "")
	}
	return slog.String(KeyError, err.Error())
}

// Email returns an "email" attribute with the local part masked:
// a***@example.com. Guest addresses are never logged raw.
func Email(addr string) slog.Attr { return slog.String("email", MaskEmail(addr)) }

// Phone returns a "phone" attribute with the middle digits masked: +9198******78.
func Phone(p string) slog.Attr { return slog.String("phone", MaskPhone(p)) }

// Token returns a lock token attribute cut to its first 8 characters: enough to
// correlate log lines, not enough to forge a release.
func Token(tok string) slog.Attr {
	if len(tok) > 8 {
		tok = tok[:8]
	}
	return slog.String(KeyLockToken, tok)
}

// MaskEmail keeps the first character of the local part and the whole domain.
// Input without an "@" is fully masked.
func MaskEmail(addr string) string {
	if addr == "" {
		return ""
	}
	at := strings.LastIndexByte(addr, '@')
	if at <= 0 {
		return "***"
	}
	return addr[:1] + "***" + addr[at:]
}

// MaskPhone keeps the first five and the last two characters, masking the rest.
func MaskPhone(s string) string {
	const keepHead, keepTail = 5, 2
	if s == "" {
		return ""
	}
	if len(s) < keepHead+keepTail+1 {
		return "***"
	}
	return s[:keepHead] + strings.Repeat("*", len(s)-keepHead-keepTail) + s[len(s)-keepTail:]
}
