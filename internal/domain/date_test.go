package domain

import (
	"encoding/json"
	"testing"
	"time"
)

func mustLoc(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("load %s: %v", name, err)
	}
	return loc
}

func TestDateOf_HotelTimezoneDecidesToday(t *testing.T) {
	t.Parallel()
	ist := mustLoc(t, "Asia/Kolkata")
	// 20:00 UTC on Dec 23 is 01:30 IST on Dec 24.
	instant := time.Date(2026, 12, 23, 20, 0, 0, 0, time.UTC)

	if got, want := DateOf(instant, ist), NewDate(2026, 12, 24); got != want {
		t.Errorf("DateOf(IST) = %s, want %s", got, want)
	}
	if got, want := DateOf(instant, time.UTC), NewDate(2026, 12, 23); got != want {
		t.Errorf("DateOf(UTC) = %s, want %s", got, want)
	}
}

func TestNights(t *testing.T) {
	t.Parallel()
	d := func(y int, m time.Month, day int) Date { return NewDate(y, m, day) }
	tests := []struct {
		name         string
		checkIn, out Date
		wantFirst    Date
		wantLast     Date
		wantN        int
	}{
		{"one night", d(2026, 12, 24), d(2026, 12, 25), d(2026, 12, 24), d(2026, 12, 24), 1},
		{"two nights", d(2026, 12, 24), d(2026, 12, 26), d(2026, 12, 24), d(2026, 12, 25), 2},
		{"over new year", d(2026, 12, 30), d(2027, 1, 2), d(2026, 12, 30), d(2027, 1, 1), 3},
		{"leap day", d(2028, 2, 28), d(2028, 3, 1), d(2028, 2, 28), d(2028, 2, 29), 2},
		{"thirty nights", d(2026, 1, 1), d(2026, 1, 31), d(2026, 1, 1), d(2026, 1, 30), 30},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := Nights(tt.checkIn, tt.out)
			if len(got) != tt.wantN {
				t.Fatalf("len = %d, want %d (%v)", len(got), tt.wantN, got)
			}
			if got[0] != tt.wantFirst || got[len(got)-1] != tt.wantLast {
				t.Errorf("nights = %s..%s, want %s..%s", got[0], got[len(got)-1], tt.wantFirst, tt.wantLast)
			}
		})
	}
}

func TestNights_EmptyUnlessCheckOutAfterCheckIn(t *testing.T) {
	t.Parallel()
	day := NewDate(2026, 12, 24)
	if got := Nights(day, day); got != nil {
		t.Errorf("same day: got %v, want nil", got)
	}
	if got := Nights(day, day.AddDays(-1)); got != nil {
		t.Errorf("reversed: got %v, want nil", got)
	}
}

func TestDate_JSONRoundTrip(t *testing.T) {
	t.Parallel()
	in := struct {
		D Date `json:"d"`
	}{NewDate(2026, 12, 24)}
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"d":"2026-12-24"}` {
		t.Fatalf("marshal = %s", b)
	}
	var out struct {
		D Date `json:"d"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	if out.D != in.D {
		t.Errorf("round trip = %s, want %s", out.D, in.D)
	}
	if err := json.Unmarshal([]byte(`{"d":"24/12/2026"}`), &out); err == nil {
		t.Error("want an error for a non-ISO date")
	}
}

func TestTimeOfDay_At_IsZoneAndDSTCorrect(t *testing.T) {
	t.Parallel()
	checkin := TimeOfDay{Hour: 14}

	ist := mustLoc(t, "Asia/Kolkata")
	got := checkin.At(NewDate(2026, 12, 24), ist)
	if want := time.Date(2026, 12, 24, 8, 30, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("IST: got %s, want %s", got.UTC(), want)
	}

	// 2027-03-28 is the day the UK moves to BST (UTC+1) at 01:00 UTC.
	// Midnight + 14h would give 15:00 local; time.Date gives 14:00 local.
	london := mustLoc(t, "Europe/London")
	got = checkin.At(NewDate(2027, 3, 28), london)
	if want := time.Date(2027, 3, 28, 13, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("London DST day: got %s, want %s", got.UTC(), want)
	}
}

func TestParseTimeOfDay(t *testing.T) {
	t.Parallel()
	got, err := ParseTimeOfDay("14:00")
	if err != nil || got != (TimeOfDay{Hour: 14}) {
		t.Errorf("14:00 → %v, %v", got, err)
	}
	for _, bad := range []string{"", "2pm", "25:00", "14:60", "14"} {
		if _, err := ParseTimeOfDay(bad); err == nil {
			t.Errorf("%q: want an error", bad)
		}
	}
}
