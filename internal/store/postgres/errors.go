package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

// Postgres error codes we branch on (https://www.postgresql.org/docs/17/errcodes-appendix.html).
const (
	codeUniqueViolation     = "23505"
	codeForeignKeyViolation = "23503"
	codeCheckViolation      = "23514"
	codeQueryCanceled       = "57014" // includes statement_timeout
	codeAdminShutdown       = "57P01"
	codeCrashShutdown       = "57P02"
	codeCannotConnectNow    = "57P03"
	codeTooManyConnections  = "53300"
	classConnection         = "08"
)

// mapErr converts a driver error into a domain error, keeping the original in
// the chain (multi-%w) so logs keep the Postgres detail while errors.Is sees the
// domain error. It is called once, at the method boundary. Errors that already
// carry a domain classification pass through unchanged.
//
// A CHECK violation is never mapped to a domain error here: the constraints are
// the last line of defence (IMPLEMENTATION_PLAN.md §5.1, F13), so hitting one
// means a bug above it. It stays a 500, with the constraint name in the log.
// The one statement that expects a violation (UpdateHotel's overbooking
// change, F6) checks for it itself, before calling mapErr.
func mapErr(err error) error {
	switch {
	case err == nil:
		return nil
	case isDomain(err):
		return err
	case errors.Is(err, pgx.ErrNoRows):
		return fmt.Errorf("%w: %w", domain.ErrNotFound, err)
	case errors.Is(err, context.Canceled):
		return err // the caller went away; nothing to classify
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%w: %w", domain.ErrUnavailable, err)
	}

	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case codeUniqueViolation:
			return fmt.Errorf("%w: %s: %w", domain.ErrConflict, pgErr.ConstraintName, err)
		case codeForeignKeyViolation:
			return fmt.Errorf("%w: %s: %w", domain.ErrNotFound, pgErr.ConstraintName, err)
		case codeCheckViolation:
			return fmt.Errorf("check constraint %s violated (a bug above the database): %w", pgErr.ConstraintName, err)
		case codeQueryCanceled, codeAdminShutdown, codeCrashShutdown, codeCannotConnectNow, codeTooManyConnections:
			return fmt.Errorf("%w: %w", domain.ErrUnavailable, err)
		}
		if strings.HasPrefix(pgErr.Code, classConnection) {
			return fmt.Errorf("%w: %w", domain.ErrUnavailable, err)
		}
		return err
	}

	var connErr *pgconn.ConnectError
	if errors.As(err, &connErr) {
		return fmt.Errorf("%w: %w", domain.ErrUnavailable, err)
	}
	return err
}

// isCheckViolation reports whether err is a violation of the named CHECK
// constraint. Tests use it to prove the constraint holds (F13), and
// UpdateHotel to report an overbooking change below what's reserved.
func isCheckViolation(err error, constraint string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == codeCheckViolation && pgErr.ConstraintName == constraint
}

// isNoRows reports whether a single-row query matched nothing.
func isNoRows(err error) bool { return errors.Is(err, pgx.ErrNoRows) }

func isDomain(err error) bool {
	var ve *domain.ValidationError
	return errors.Is(err, domain.ErrNotFound) ||
		errors.Is(err, domain.ErrConflict) ||
		errors.Is(err, domain.ErrUnavailable) ||
		errors.Is(err, domain.ErrBelowReserved) ||
		errors.Is(err, domain.ErrNotBookable) ||
		errors.Is(err, domain.ErrSoldOut) ||
		errors.Is(err, domain.ErrSlotBusy) ||
		errors.Is(err, domain.ErrInvalidState) ||
		errors.Is(err, domain.ErrIdempotencyMismatch) ||
		errors.Is(err, domain.ErrWaitlistEntryNotWaiting) ||
		errors.As(err, &ve)
}
