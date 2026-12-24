package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/platform/logging"
)

// Errors that exist only at the HTTP layer.
var (
	errUnauthorized           = errors.New("missing or invalid X-Admin-Key")
	errNoUser                 = errors.New("missing X-User-ID")
	errIdempotencyKeyRequired = errors.New("the Idempotency-Key header is required")
	errNoRoute                = errors.New("no such route")
	errPanic                  = errors.New("handler panic")
	// errLatePayment: the payment was captured after the hold lapsed (N4).
	errLatePayment            = errors.New("the reservation is no longer awaiting payment; the payment is refunded in full")
)

// errorBody is the one error envelope every endpoint uses (§10):
//
//	{"error": {"code": "SOLD_OUT", "message": "...", "waitlist_eligible": true, "request_id": "..."}}
type errorBody struct {
	Error errorDetail `json:"error"`
}

type errorDetail struct {
	Code             string `json:"code"`
	Message          string `json:"message"`
	Field            string `json:"field,omitempty"`
	WaitlistEligible bool   `json:"waitlist_eligible,omitempty"`
	RequestID        string `json:"request_id,omitempty"`
}

type apiError struct {
	status int
	detail errorDetail
	// retryAfter, if set, is sent as the Retry-After header (seconds).
	retryAfter string
}

func e(status int, code, msg string) apiError {
	return apiError{status: status, detail: errorDetail{Code: code, Message: msg}}
}

// classify maps an error to its response (§10). Most specific first. The
// message of an unknown error is never sent: internals don't leak to clients.
func classify(err error) apiError {
	var (
		mbe *http.MaxBytesError
		ve  *domain.ValidationError
	)
	switch {
	case errors.As(err, &mbe):
		return e(http.StatusRequestEntityTooLarge, "REQUEST_TOO_LARGE", "request body is too large")
	case errors.As(err, &ve):
		ae := e(http.StatusBadRequest, "VALIDATION_FAILED", ve.Error())
		ae.detail.Field = ve.Field
		return ae
	case errors.Is(err, errIdempotencyKeyRequired):
		return e(http.StatusBadRequest, "IDEMPOTENCY_KEY_REQUIRED", errIdempotencyKeyRequired.Error())
	case errors.Is(err, errUnauthorized):
		return e(http.StatusUnauthorized, "UNAUTHORIZED", errUnauthorized.Error())
	case errors.Is(err, errNoUser):
		return e(http.StatusUnauthorized, "UNAUTHORIZED", errNoUser.Error())
	case errors.Is(err, domain.ErrForbidden):
		return e(http.StatusForbidden, "FORBIDDEN", "forbidden")
	case errors.Is(err, domain.ErrNotBookable):
		return e(http.StatusNotFound, "NOT_BOOKABLE", domain.ErrNotBookable.Error())
	case errors.Is(err, domain.ErrNotFound), errors.Is(err, errNoRoute):
		return e(http.StatusNotFound, "NOT_FOUND", "not found")
	case errors.Is(err, domain.ErrSoldOut):
		ae := e(http.StatusConflict, "SOLD_OUT", domain.ErrSoldOut.Error())
		ae.detail.WaitlistEligible = true
		return ae
	case errors.Is(err, domain.ErrSlotBusy):
		ae := e(http.StatusConflict, "SLOT_BUSY", domain.ErrSlotBusy.Error())
		ae.retryAfter = "1"
		return ae
	case errors.Is(err, errLatePayment):
		return e(http.StatusConflict, "INVALID_STATE", errLatePayment.Error())
	case errors.Is(err, domain.ErrWaitlistEntryNotWaiting):
		return e(http.StatusConflict, "INVALID_STATE", domain.ErrWaitlistEntryNotWaiting.Error())
	case errors.Is(err, domain.ErrInvalidState):
		return e(http.StatusConflict, "INVALID_STATE", domain.ErrInvalidState.Error())
	case errors.Is(err, domain.ErrCancellationNotAllowed):
		return e(http.StatusConflict, "CANCELLATION_NOT_ALLOWED", domain.ErrCancellationNotAllowed.Error())
	case errors.Is(err, domain.ErrAvailableBookDirectly):
		return e(http.StatusConflict, "AVAILABLE_BOOK_DIRECTLY", domain.ErrAvailableBookDirectly.Error())
	case errors.Is(err, domain.ErrBelowReserved):
		return e(http.StatusConflict, "BELOW_RESERVED", domain.ErrBelowReserved.Error())
	case errors.Is(err, domain.ErrIdempotencyMismatch):
		return e(http.StatusUnprocessableEntity, "IDEMPOTENCY_MISMATCH", domain.ErrIdempotencyMismatch.Error())
	case errors.Is(err, domain.ErrConflict):
		return e(http.StatusConflict, "CONFLICT", "conflict")
	case errors.Is(err, domain.ErrUnavailable), errors.Is(err, context.DeadlineExceeded):
		ae := e(http.StatusServiceUnavailable, "UNAVAILABLE", "temporarily unavailable; retry")
		ae.retryAfter = "1"
		return ae
	}
	return e(http.StatusInternalServerError, "INTERNAL", "internal error")
}

// errorWriter is the only place that turns errors into HTTP responses.
type errorWriter struct {
	log *slog.Logger
}

// write sends the error envelope for err. Server-side failures are logged here,
// once, with the request ID; client errors are not (the access log has them).
func (ew *errorWriter) write(w http.ResponseWriter, r *http.Request, err error) {
	ae := classify(err)
	id := requestIDFrom(r.Context())
	ae.detail.RequestID = id
	if ae.retryAfter != "" {
		w.Header().Set("Retry-After", ae.retryAfter)
	}
	switch {
	case ae.status == http.StatusServiceUnavailable:
		ew.log.WarnContext(r.Context(), "dependency unavailable", slog.String(logging.KeyRequestID, id), logging.Err(err))
	case ae.status >= http.StatusInternalServerError:
		ew.log.ErrorContext(r.Context(), "request failed", slog.String(logging.KeyRequestID, id), logging.Err(err))
	}
	writeJSON(w, ae.status, errorBody{Error: ae.detail})
}
