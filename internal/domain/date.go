// Package domain holds the system's pure types: dates, money, hotels,
// reservations, waitlist entries, refunds, their states and the errors callers
// branch on. It does no I/O and imports only the standard library and uuid.
package domain

import (
	"fmt"
	"time"
)

// DateLayout is the wire and database format of a Date.
const DateLayout = "2006-01-02"

// Date is a calendar date with no time zone: a stay night, a check-in day.
// Using time.Time for these is how "today in IST is tomorrow in UTC" bugs
// happen (IMPLEMENTATION_PLAN.md §17).
//
// The zero Date is not a valid date; IsZero reports it. Dates are comparable
// with == and usable as map keys.
type Date struct {
	t time.Time // always midnight UTC
}

// NewDate returns the date y-m-d. Out-of-range values normalise the way
// time.Date does (month 13 is January of the next year).
func NewDate(y int, m time.Month, d int) Date {
	return Date{t: time.Date(y, m, d, 0, 0, 0, 0, time.UTC)}
}

// ParseDate parses YYYY-MM-DD.
func ParseDate(s string) (Date, error) {
	t, err := time.Parse(DateLayout, s)
	if err != nil {
		return Date{}, fmt.Errorf("date %q: want YYYY-MM-DD", s)
	}
	return Date{t: t}, nil
}

// DateOf returns the calendar date of instant t in loc.
func DateOf(t time.Time, loc *time.Location) Date {
	y, m, d := t.In(loc).Date()
	return NewDate(y, m, d)
}

// DateFromTime returns the calendar date of t in t's own location. The store
// uses it for DATE columns, which pgx scans as midnight UTC.
func DateFromTime(t time.Time) Date {
	y, m, d := t.Date()
	return NewDate(y, m, d)
}

// IsZero reports whether d is the zero Date.
func (d Date) IsZero() bool { return d.t.IsZero() }

// String returns YYYY-MM-DD.
func (d Date) String() string { return d.t.Format(DateLayout) }

// Time returns midnight UTC of d, the value the store passes for a DATE
// parameter.
func (d Date) Time() time.Time { return d.t }

// AddDays returns d plus n days (n may be negative).
func (d Date) AddDays(n int) Date { return Date{t: d.t.AddDate(0, 0, n)} }

// Before reports whether d is earlier than o.
func (d Date) Before(o Date) bool { return d.t.Before(o.t) }

// After reports whether d is later than o.
func (d Date) After(o Date) bool { return d.t.After(o.t) }

// DaysUntil returns the number of days from d to o (negative if o is earlier).
func (d Date) DaysUntil(o Date) int {
	return int(o.t.Sub(d.t).Hours() / 24)
}

// MarshalText implements encoding.TextMarshaler (JSON uses it).
func (d Date) MarshalText() ([]byte, error) { return []byte(d.String()), nil }

// UnmarshalText implements encoding.TextUnmarshaler.
func (d *Date) UnmarshalText(b []byte) error {
	p, err := ParseDate(string(b))
	if err != nil {
		return err
	}
	*d = p
	return nil
}

// Nights returns the stay nights of [checkIn, checkOut): a stay from the 24th to
// the 26th is the nights of the 24th and the 25th. It returns nil unless
// checkOut is after checkIn.
func Nights(checkIn, checkOut Date) []Date {
	n := checkIn.DaysUntil(checkOut)
	if n <= 0 {
		return nil
	}
	out := make([]Date, n)
	for i := range out {
		out[i] = checkIn.AddDays(i)
	}
	return out
}

// TimeOfDay is a wall-clock time without a date: a hotel's check-in time.
type TimeOfDay struct {
	Hour, Minute int
}

// ParseTimeOfDay parses HH:MM (24-hour).
func ParseTimeOfDay(s string) (TimeOfDay, error) {
	t, err := time.Parse("15:04", s)
	if err != nil {
		return TimeOfDay{}, fmt.Errorf("time %q: want HH:MM", s)
	}
	return TimeOfDay{Hour: t.Hour(), Minute: t.Minute()}, nil
}

// String returns HH:MM.
func (t TimeOfDay) String() string { return fmt.Sprintf("%02d:%02d", t.Hour, t.Minute) }

// MarshalText implements encoding.TextMarshaler.
func (t TimeOfDay) MarshalText() ([]byte, error) { return []byte(t.String()), nil }

// UnmarshalText implements encoding.TextUnmarshaler.
func (t *TimeOfDay) UnmarshalText(b []byte) error {
	p, err := ParseTimeOfDay(string(b))
	if err != nil {
		return err
	}
	*t = p
	return nil
}

// At returns the instant of t on date d in loc. It is built with time.Date, not
// by adding a duration to midnight, so it is right on DST-change days.
func (t TimeOfDay) At(d Date, loc *time.Location) time.Time {
	y, m, day := d.t.Date()
	return time.Date(y, m, day, t.Hour, t.Minute, 0, 0, loc)
}
