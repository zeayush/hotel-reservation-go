package domain

import (
	"errors"
	"fmt"
)

// Sentinel errors that callers branch on with errors.Is. httpapi/errors.go maps
// each to one HTTP status (IMPLEMENTATION_PLAN.md §10).
var (
	ErrNotFound                = errors.New("not found")
	ErrForbidden               = errors.New("forbidden")
	ErrConflict                = errors.New("conflict")
	ErrUnavailable             = errors.New("temporarily unavailable")
	ErrNotBookable             = errors.New("slot not created for one or more nights")
	ErrSoldOut                 = errors.New("sold out")
	ErrSlotBusy                = errors.New("slot busy; retry shortly")
	ErrInvalidState            = errors.New("invalid state for this operation")
	ErrIdempotencyMismatch     = errors.New("idempotency key reused with a different request")
	ErrAvailableBookDirectly   = errors.New("available: book directly instead of joining the waitlist")
	ErrCancellationNotAllowed  = errors.New("cancellation not allowed by policy")
	ErrWaitlistEntryNotWaiting = errors.New("waitlist entry is not waiting")
	ErrBelowReserved           = errors.New("inventory below rooms already reserved")
)

// ValidationError is a request that is malformed or out of range. Field is the
// JSON field or query parameter at fault, if there is one.
type ValidationError struct {
	Field string
	Msg   string
}

func (e *ValidationError) Error() string {
	if e.Field == "" {
		return e.Msg
	}
	return fmt.Sprintf("%s: %s", e.Field, e.Msg)
}

// Invalid returns a *ValidationError for field.
func Invalid(field, format string, args ...any) error {
	return &ValidationError{Field: field, Msg: fmt.Sprintf(format, args...)}
}
