package config

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// reader reads typed values from an environment and collects every error instead
// of stopping at the first, so a misconfigured deployment reports all of its
// problems in one start-up attempt.
type reader struct {
	get  func(string) string
	errs []error
}

func (r *reader) fail(key, format string, args ...any) {
	r.errs = append(r.errs, fmt.Errorf("%s: "+format, append([]any{key}, args...)...))
}

func (r *reader) str(key, def string) string {
	if v := strings.TrimSpace(r.get(key)); v != "" {
		return v
	}
	return def
}

func (r *reader) required(key string) string {
	v := strings.TrimSpace(r.get(key))
	if v == "" {
		r.fail(key, "required")
	}
	return v
}

func (r *reader) requiredSecret(key string) Secret { return Secret(r.required(key)) }

func (r *reader) int(key string, def int) int {
	v := strings.TrimSpace(r.get(key))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		r.fail(key, "not an integer: %q", v)
		return def
	}
	return n
}

// bool accepts true/false (and strconv's 1/0, t/f forms).
func (r *reader) bool(key string, def bool) bool {
	v := strings.TrimSpace(r.get(key))
	if v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		r.fail(key, "want true or false, got %q", v)
		return def
	}
	return b
}

// dur parses a Go duration. A bare number ("30") is an error, not 30ns:
// time.ParseDuration requires a unit for anything but "0".
func (r *reader) dur(key string, def time.Duration) time.Duration {
	v := strings.TrimSpace(r.get(key))
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		r.fail(key, "not a duration (want e.g. 500ms, 5s, 1m): %q", v)
		return def
	}
	return d
}

func (r *reader) err() error { return errors.Join(r.errs...) }
