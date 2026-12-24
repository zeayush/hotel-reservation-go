package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

// decodeStrict decodes exactly one JSON value from the body into dst. Unknown
// fields and trailing data ({"a":1}{"b":2}) are rejected. Malformed input is a
// *domain.ValidationError (400); an oversized body keeps its
// *http.MaxBytesError (413).
func decodeStrict(r *http.Request, dst any) error {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return decodeError(err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return err
		}
		return &domain.ValidationError{Msg: "request body must contain a single JSON value"}
	}
	return nil
}

func decodeError(err error) error {
	var (
		mbe    *http.MaxBytesError
		syntax *json.SyntaxError
		typ    *json.UnmarshalTypeError
	)
	switch {
	case errors.As(err, &mbe):
		return err
	case errors.Is(err, io.EOF):
		return &domain.ValidationError{Msg: "request body is empty"}
	case errors.Is(err, io.ErrUnexpectedEOF):
		return &domain.ValidationError{Msg: "request body is truncated JSON"}
	case errors.As(err, &syntax):
		return &domain.ValidationError{Msg: fmt.Sprintf("malformed JSON at offset %d", syntax.Offset)}
	case errors.As(err, &typ):
		field := typ.Field
		if field == "" {
			field = "body"
		}
		return &domain.ValidationError{Field: field, Msg: "must be " + typ.Type.String()}
	}
	// encoding/json has no typed error for unknown fields; this string is its
	// documented format.
	if name, ok := strings.CutPrefix(err.Error(), "json: unknown field "); ok {
		return &domain.ValidationError{Field: strings.Trim(name, `"`), Msg: "unknown field"}
	}
	// What's left comes from our own UnmarshalText methods (domain.Date,
	// domain.TimeOfDay), whose messages are written for the client.
	return &domain.ValidationError{Msg: err.Error()}
}

// writeJSON marshals v and writes it with status. v is always one of this
// package's DTOs, so a marshal failure is a bug: it becomes a bare 500.
func writeJSON(w http.ResponseWriter, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		http.Error(w, `{"error":{"code":"INTERNAL","message":"internal error"}}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body) // a write error means the client went away
}
