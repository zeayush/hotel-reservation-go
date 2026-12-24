package refund

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
)

const tieredSpec = `{"name":"tiered","params":{"tiers":[
	{"min_hours":0,"percent":0},{"min_hours":168,"percent":100},{"min_hours":48,"percent":50}]}}`

var checkin = time.Date(2027, time.March, 20, 14, 0, 0, 0, time.FixedZone("IST", 5*3600+1800))

func parse(t *testing.T, raw string) Policy {
	t.Helper()
	p, err := DefaultRegistry().Parse(json.RawMessage(raw))
	if err != nil {
		t.Fatalf("parse %s: %v", raw, err)
	}
	return p
}

func refundAt(t *testing.T, p Policy, before time.Duration) (int64, error) {
	t.Helper()
	d, err := p.Evaluate(Input{AmountPaise: 1_800_001, CheckinAt: checkin, Now: checkin.Add(-before)})
	return d.RefundPaise, err
}

func TestTieredBoundaries(t *testing.T) {
	p := parse(t, tieredSpec)
	for _, tc := range []struct {
		before time.Duration
		want   int64
	}{
		{200 * time.Hour, 1_800_001},
		{168 * time.Hour, 1_800_001},              // exactly 7 days: the higher tier
		{168*time.Hour - time.Minute, 900_000},    // 50%, rounded down
		{72 * time.Hour, 900_000},                 // 3 days before
		{48 * time.Hour, 900_000},                 // exactly 48h
		{47*time.Hour + 59*time.Minute, 0},        // 47h59m
		{0, 0},                                    // at check-in
		{-time.Hour, 0},                           // after check-in: no tier reached
	} {
		got, err := refundAt(t, p, tc.before)
		if err != nil || got != tc.want {
			t.Errorf("%s before check-in: refund = %d, %v; want %d", tc.before, got, err, tc.want)
		}
	}
}

func TestFullAndNone(t *testing.T) {
	if got, _ := refundAt(t, parse(t, `{"name":"full"}`), time.Hour); got != 1_800_001 {
		t.Errorf("full = %d", got)
	}
	if got, _ := refundAt(t, parse(t, `{"name":"none"}`), 1000*time.Hour); got != 0 {
		t.Errorf("none = %d", got)
	}
}

func TestNoAfterCheckin(t *testing.T) {
	p := parse(t, `{"name":"no_after_checkin","params":{"inner":`+tieredSpec+`}}`)
	if got, err := refundAt(t, p, 72*time.Hour); err != nil || got != 900_000 {
		t.Errorf("3 days before: %d, %v; want the inner policy's 900000", got, err)
	}
	if _, err := refundAt(t, p, 0); !errors.Is(err, domain.ErrCancellationNotAllowed) {
		t.Errorf("at check-in: err = %v, want ErrCancellationNotAllowed", err)
	}
	if _, err := refundAt(t, p, -time.Minute); !errors.Is(err, domain.ErrCancellationNotAllowed) {
		t.Errorf("after check-in: err = %v, want ErrCancellationNotAllowed", err)
	}
	if got, _ := refundAt(t, parse(t, `{"name":"no_after_checkin"}`), time.Minute); got != 1_800_001 {
		t.Errorf("default inner: refund = %d, want full", got)
	}
}

func TestParseRejects(t *testing.T) {
	for _, raw := range []string{
		`[]`,
		`{"name":"half"}`,
		`{"name":"full","extra":1}`,
		`{"name":"tiered"}`,
		`{"name":"tiered","params":{"tiers":[]}}`,
		`{"name":"tiered","params":{"tiers":[{"min_hours":48,"percent":150}]}}`,
		`{"name":"tiered","params":{"tiers":[{"min_hours":-1,"percent":10}]}}`,
		`{"name":"tiered","params":{"tiers":[{"min_hours":48,"percent":10},{"min_hours":48,"percent":20}]}}`,
		`{"name":"no_after_checkin","params":{"inner":{"name":"nope"}}}`,
	} {
		_, err := DefaultRegistry().Parse(json.RawMessage(raw))
		var ve *domain.ValidationError
		if !errors.As(err, &ve) {
			t.Errorf("%s: err = %v, want a validation error", raw, err)
		}
	}
}
