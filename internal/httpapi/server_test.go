package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/zeayush/hotel-reservation-go/internal/catalog"
	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/inventory"
	"github.com/zeayush/hotel-reservation-go/internal/platform/clock"
	"github.com/zeayush/hotel-reservation-go/internal/platform/ids"
)

const testAdminKey = "test-admin-key-0123456789"

// fakeInventory records calls and returns what its fields say. A nil func
// field fails the test if called.
type fakeInventory struct {
	t *testing.T

	createSlots  func(rt int64, first, last domain.Date, total int) (inventory.SlotsResult, error)
	patchSlot    func(rt int64, night domain.Date, total int) (inventory.PatchResult, error)
	availability func(ctx context.Context, hotelID int64, in, out domain.Date, rooms int) (inventory.Availability, error)
}

func (f *fakeInventory) CreateSlots(_ context.Context, rt int64, first, last domain.Date, total int) (inventory.SlotsResult, error) {
	if f.createSlots == nil {
		f.t.Fatal("unexpected CreateSlots")
	}
	return f.createSlots(rt, first, last, total)
}

func (f *fakeInventory) PatchSlot(_ context.Context, rt int64, night domain.Date, total int) (inventory.PatchResult, error) {
	if f.patchSlot == nil {
		f.t.Fatal("unexpected PatchSlot")
	}
	return f.patchSlot(rt, night, total)
}

func (f *fakeInventory) Availability(ctx context.Context, hotelID int64, in, out domain.Date, rooms int) (inventory.Availability, error) {
	if f.availability == nil {
		f.t.Fatal("unexpected Availability")
	}
	return f.availability(ctx, hotelID, in, out, rooms)
}

type harness struct {
	srv             *Server
	catalog         *fakeCatalog
	rates           *fakeRates
	inv             *fakeInventory
	booking         *fakeBooking
	waitlist        *fakeWaitlist
	clock           *clock.Manual
	pgErr, redisErr error
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{
		catalog:  &fakeCatalog{t: t},
		rates:    &fakeRates{t: t},
		inv:      &fakeInventory{t: t},
		booking:  &fakeBooking{t: t},
		waitlist: &fakeWaitlist{t: t},
		clock:    clock.NewManual(time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)),
	}
	h.srv = New(Deps{
		Log:            slog.New(slog.DiscardHandler),
		Clock:          h.clock,
		IDs:            &ids.Seq{},
		Catalog:        h.catalog,
		Rates:          h.rates,
		Inventory:      h.inv,
		Booking:        h.booking,
		Waitlist:       h.waitlist,
		PingPostgres:   func(context.Context) error { return h.pgErr },
		PingRedis:      func(context.Context) error { return h.redisErr },
		AdminKey:       testAdminKey,
		RequestTimeout: 2 * time.Second,
	})
	return h
}

// call is one request to the handler under test.
type call struct {
	method, path, body string
	admin              bool
	header             map[string]string
}

func (h *harness) do(t *testing.T, r call) *httptest.ResponseRecorder {
	t.Helper()
	var body io.Reader
	if r.body != "" {
		body = strings.NewReader(r.body)
	}
	hr := httptest.NewRequestWithContext(t.Context(), r.method, r.path, body)
	if r.admin {
		hr.Header.Set("X-Admin-Key", testAdminKey)
	}
	for k, v := range r.header {
		hr.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(rec, hr)
	return rec
}

func decodeErr(t *testing.T, rec *httptest.ResponseRecorder) errorDetail {
	t.Helper()
	var b errorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil {
		t.Fatalf("error body %q: %v", rec.Body.String(), err)
	}
	return b.Error
}

func wantStatus(t *testing.T, rec *httptest.ResponseRecorder, want int) {
	t.Helper()
	if rec.Code != want {
		t.Fatalf("status = %d, want %d; body %s", rec.Code, want, rec.Body.String())
	}
}

func TestAdminRoutesRequireKey(t *testing.T) {
	h := newHarness(t)
	for _, key := range []string{"", "wrong-key-wrong-key-0000"} {
		rec := h.do(t, call{method: "POST", path: "/v1/hotels", body: `{"name":"x"}`, header: map[string]string{"X-Admin-Key": key}})
		wantStatus(t, rec, http.StatusUnauthorized)
		if d := decodeErr(t, rec); d.Code != "UNAUTHORIZED" || d.RequestID == "" {
			t.Errorf("key %q: error = %+v, want UNAUTHORIZED with a request_id", key, d)
		}
	}
}

func TestCreateHotel(t *testing.T) {
	h := newHarness(t)
	var got catalog.HotelInput
	h.catalog.createHotel = func(in catalog.HotelInput) (domain.Hotel, error) {
		got = in
		return domain.Hotel{ID: 7, Name: in.Name, Timezone: "Asia/Kolkata", CheckinTime: *in.CheckinTime, OverbookingPct: *in.OverbookingPct}, nil
	}
	rec := h.do(t, call{
		method: "POST", path: "/v1/hotels", admin: true,
		body: `{"name":"Sea View","timezone":"Asia/Kolkata","checkin_time":"13:30","overbooking_pct":5}`,
	})
	wantStatus(t, rec, http.StatusCreated)
	if got.CheckinTime == nil || *got.CheckinTime != (domain.TimeOfDay{Hour: 13, Minute: 30}) {
		t.Errorf("checkin_time = %v, want 13:30", got.CheckinTime)
	}
	if got.OverbookingPct == nil || *got.OverbookingPct != 5 {
		t.Errorf("overbooking_pct = %v, want 5", got.OverbookingPct)
	}
	if loc := rec.Header().Get("Location"); loc != "/v1/hotels/7" {
		t.Errorf("Location = %q", loc)
	}
	var resp hotelResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.ID != 7 || resp.CheckinTime.String() != "13:30" || resp.OverbookingPct != 5 {
		t.Errorf("response = %+v", resp)
	}
}

func TestStrictDecoding(t *testing.T) {
	h := newHarness(t)
	tests := []struct {
		name, body string
		status     int
		field      string
	}{
		{"unknown field", `{"name":"x","stars":5}`, http.StatusBadRequest, "stars"},
		{"trailing value", `{"name":"x"}{"name":"y"}`, http.StatusBadRequest, ""},
		{"wrong type", `{"name":5}`, http.StatusBadRequest, "name"},
		{"truncated", `{"name":`, http.StatusBadRequest, ""},
		{"empty", ``, http.StatusBadRequest, ""},
		{"bad time", `{"name":"x","checkin_time":"25:00"}`, http.StatusBadRequest, ""},
		{"too large", `{"name":"` + strings.Repeat("a", maxBodyBytes) + `"}`, http.StatusRequestEntityTooLarge, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := h.do(t, call{method: "POST", path: "/v1/hotels", admin: true, body: tt.body})
			wantStatus(t, rec, tt.status)
			d := decodeErr(t, rec)
			if tt.status == http.StatusBadRequest && d.Code != "VALIDATION_FAILED" {
				t.Errorf("code = %s, want VALIDATION_FAILED", d.Code)
			}
			if tt.field != "" && d.Field != tt.field {
				t.Errorf("field = %q, want %q", d.Field, tt.field)
			}
		})
	}
}

func TestCreateRoomType(t *testing.T) {
	h := newHarness(t)
	var (
		gotHotel int64
		got      catalog.RoomTypeInput
	)
	h.catalog.createRoomType = func(hotelID int64, in catalog.RoomTypeInput) (domain.RoomType, error) {
		gotHotel, got = hotelID, in
		if hotelID == 404 {
			return domain.RoomType{}, fmt.Errorf("create room type: %w", domain.ErrNotFound)
		}
		return domain.RoomType{
			ID: 42, HotelID: hotelID, Name: in.Name, PricePaise: in.PricePaise,
			RefundPolicy: json.RawMessage(`{"name":"full"}`),
		}, nil
	}

	rec := h.do(t, call{
		method: "POST", path: "/v1/hotels/7/room-types", admin: true,
		body: `{"name":"Deluxe","price_paise":600000,"refund_policy":null}`,
	})
	wantStatus(t, rec, http.StatusCreated)
	if gotHotel != 7 || got.RefundPolicy != nil {
		t.Errorf("service got %+v; want hotel 7 and a nil policy for an explicit null", got)
	}

	rec = h.do(t, call{method: "POST", path: "/v1/hotels/7/room-types", admin: true, body: `{"name":"Deluxe"}`})
	wantStatus(t, rec, http.StatusBadRequest)
	if d := decodeErr(t, rec); d.Field != "price_paise" {
		t.Errorf("field = %q, want price_paise", d.Field)
	}

	rec = h.do(t, call{method: "POST", path: "/v1/hotels/abc/room-types", admin: true, body: `{"name":"x","price_paise":1}`})
	wantStatus(t, rec, http.StatusBadRequest)

	rec = h.do(t, call{method: "POST", path: "/v1/hotels/404/room-types", admin: true, body: `{"name":"x","price_paise":1}`})
	wantStatus(t, rec, http.StatusNotFound)
}

func TestCreateSlots(t *testing.T) {
	h := newHarness(t)
	h.inv.createSlots = func(rt int64, first, last domain.Date, total int) (inventory.SlotsResult, error) {
		if rt != 42 || first.String() != "2026-12-01" || last.String() != "2026-12-03" || total != 5 {
			t.Errorf("CreateSlots(%d, %s, %s, %d)", rt, first, last, total)
		}
		return inventory.SlotsResult{
			Written: []domain.Date{first, last},
			Skipped: []domain.Date{first.AddDays(1)},
		}, nil
	}
	rec := h.do(t, call{
		method: "POST", path: "/v1/room-types/42/slots", admin: true,
		body: `{"from":"2026-12-01","to":"2026-12-03","total_inventory":5}`,
	})
	wantStatus(t, rec, http.StatusOK)
	var resp createSlotsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Written != 2 || len(resp.Skipped) != 1 || resp.Skipped[0].String() != "2026-12-02" {
		t.Errorf("response = %+v", resp)
	}

	rec = h.do(t, call{
		method: "POST", path: "/v1/room-types/42/slots", admin: true,
		body: `{"from":"2026-12-01","to":"2026-12-03"}`,
	})
	wantStatus(t, rec, http.StatusBadRequest)

	rec = h.do(t, call{
		method: "POST", path: "/v1/room-types/42/slots", admin: true,
		body: `{"from":"01/12/2026","to":"2026-12-03","total_inventory":5}`,
	})
	wantStatus(t, rec, http.StatusBadRequest)
}

func TestPatchSlot(t *testing.T) {
	h := newHarness(t)
	h.inv.patchSlot = func(_ int64, _ domain.Date, total int) (inventory.PatchResult, error) {
		if total < 3 {
			return inventory.PatchResult{}, fmt.Errorf("patch slot: %w", domain.ErrBelowReserved)
		}
		return inventory.PatchResult{Previous: 3, Total: total}, nil
	}

	rec := h.do(t, call{method: "PATCH", path: "/v1/room-types/42/slots/2026-12-24", admin: true, body: `{"total_inventory":6}`})
	wantStatus(t, rec, http.StatusOK)
	var resp patchSlotResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.PreviousTotalInventory != 3 || resp.TotalInventory != 6 || resp.Date.String() != "2026-12-24" {
		t.Errorf("response = %+v", resp)
	}

	rec = h.do(t, call{method: "PATCH", path: "/v1/room-types/42/slots/2026-12-24", admin: true, body: `{"total_inventory":1}`})
	wantStatus(t, rec, http.StatusConflict)
	if d := decodeErr(t, rec); d.Code != "BELOW_RESERVED" {
		t.Errorf("code = %s, want BELOW_RESERVED", d.Code)
	}

	rec = h.do(t, call{method: "PATCH", path: "/v1/room-types/42/slots/tomorrow", admin: true, body: `{"total_inventory":6}`})
	wantStatus(t, rec, http.StatusBadRequest)
}

func TestAvailability(t *testing.T) {
	h := newHarness(t)
	h.inv.availability = func(ctx context.Context, hotelID int64, in, out domain.Date, rooms int) (inventory.Availability, error) {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("request context has no deadline")
		}
		if hotelID != 7 || rooms != 1 {
			t.Errorf("Availability(%d, rooms=%d)", hotelID, rooms)
		}
		return inventory.Availability{
			HotelID: hotelID, CheckIn: in, CheckOut: out, Rooms: rooms,
			RoomTypes: []inventory.RoomTypeAvailability{{
				RoomType:        domain.RoomType{ID: 42, Name: "Deluxe", PricePaise: 600000},
				Available:       0,
				TotalPricePaise: 1200000,
				Nights: []inventory.NightAvailability{
					{Date: in, Exists: true, Capacity: 11, Available: 0, PricePaise: 600000},
					{Date: in.AddDays(1), Exists: true, Capacity: 11, Available: 2, PricePaise: 600000},
				},
			}},
		}, nil
	}

	// Not an admin route: no key needed.
	rec := h.do(t, call{method: "GET", path: "/v1/hotels/7/availability?check_in=2026-12-24&check_out=2026-12-26"})
	wantStatus(t, rec, http.StatusOK)
	var resp availabilityResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.RoomTypes) != 1 || len(resp.RoomTypes[0].Nights) != 2 || resp.RoomTypes[0].Nights[1].Available != 2 ||
		resp.RoomTypes[0].Nights[0].Capacity != 11 || resp.RoomTypes[0].Nights[0].PricePaise != 600000 {
		t.Errorf("response = %s", rec.Body.String())
	}

	rec = h.do(t, call{method: "GET", path: "/v1/hotels/7/availability?check_in=2026-12-24&check_out=2026-12-26&rooms=two"})
	wantStatus(t, rec, http.StatusBadRequest)
	if d := decodeErr(t, rec); d.Field != "rooms" {
		t.Errorf("field = %q, want rooms", d.Field)
	}

	rec = h.do(t, call{method: "GET", path: "/v1/hotels/7/availability?check_in=24-12-2026&check_out=2026-12-26"})
	wantStatus(t, rec, http.StatusBadRequest)
}

func TestClassify(t *testing.T) {
	tests := []struct {
		err    error
		status int
		code   string
	}{
		{domain.Invalid("rooms", "bad"), 400, "VALIDATION_FAILED"},
		{domain.ErrForbidden, 403, "FORBIDDEN"},
		{domain.ErrNotFound, 404, "NOT_FOUND"},
		{domain.ErrNotBookable, 404, "NOT_BOOKABLE"},
		{domain.ErrSoldOut, 409, "SOLD_OUT"},
		{domain.ErrSlotBusy, 409, "SLOT_BUSY"},
		{domain.ErrInvalidState, 409, "INVALID_STATE"},
		{domain.ErrCancellationNotAllowed, 409, "CANCELLATION_NOT_ALLOWED"},
		{domain.ErrAvailableBookDirectly, 409, "AVAILABLE_BOOK_DIRECTLY"},
		{domain.ErrBelowReserved, 409, "BELOW_RESERVED"},
		{domain.ErrConflict, 409, "CONFLICT"},
		{domain.ErrIdempotencyMismatch, 422, "IDEMPOTENCY_MISMATCH"},
		{domain.ErrUnavailable, 503, "UNAVAILABLE"},
		{context.DeadlineExceeded, 503, "UNAVAILABLE"},
		{errNoRoute, 404, "NOT_FOUND"},
		{errors.New("pq: something internal"), 500, "INTERNAL"},
	}
	for _, tt := range tests {
		wrapped := fmt.Errorf("layer: %w", tt.err)
		got := classify(wrapped)
		if got.status != tt.status || got.detail.Code != tt.code {
			t.Errorf("classify(%v) = %d %s, want %d %s", tt.err, got.status, got.detail.Code, tt.status, tt.code)
		}
	}
	if !classify(domain.ErrSoldOut).detail.WaitlistEligible {
		t.Error("SOLD_OUT must carry waitlist_eligible")
	}
	if got := classify(errors.New("secret dsn postgres://u:p@h")); strings.Contains(got.detail.Message, "dsn") {
		t.Errorf("internal error message leaked: %q", got.detail.Message)
	}
}

func TestSlotBusySetsRetryAfter(t *testing.T) {
	h := newHarness(t)
	h.inv.availability = func(context.Context, int64, domain.Date, domain.Date, int) (inventory.Availability, error) {
		return inventory.Availability{}, domain.ErrSlotBusy
	}
	rec := h.do(t, call{method: "GET", path: "/v1/hotels/7/availability?check_in=2026-12-24&check_out=2026-12-26"})
	wantStatus(t, rec, http.StatusConflict)
	if got := rec.Header().Get("Retry-After"); got != "1" {
		t.Errorf("Retry-After = %q, want 1", got)
	}
}

func TestPanicIsRecovered(t *testing.T) {
	h := newHarness(t)
	h.inv.availability = func(context.Context, int64, domain.Date, domain.Date, int) (inventory.Availability, error) {
		panic("boom")
	}
	rec := h.do(t, call{method: "GET", path: "/v1/hotels/7/availability?check_in=2026-12-24&check_out=2026-12-26"})
	wantStatus(t, rec, http.StatusInternalServerError)
	if d := decodeErr(t, rec); d.Code != "INTERNAL" || strings.Contains(d.Message, "boom") {
		t.Errorf("error = %+v", d)
	}
}

func TestUnknownRouteIsJSON404(t *testing.T) {
	h := newHarness(t)
	rec := h.do(t, call{method: "GET", path: "/v1/nope"})
	wantStatus(t, rec, http.StatusNotFound)
	if d := decodeErr(t, rec); d.Code != "NOT_FOUND" {
		t.Errorf("code = %s", d.Code)
	}
}

func TestRequestID(t *testing.T) {
	h := newHarness(t)
	rec := h.do(t, call{method: "GET", path: "/healthz", header: map[string]string{"X-Request-ID": "abc-123"}})
	if got := rec.Header().Get("X-Request-ID"); got != "abc-123" {
		t.Errorf("X-Request-ID = %q, want the caller's", got)
	}

	rec = h.do(t, call{method: "GET", path: "/healthz", header: map[string]string{"X-Request-ID": "bad id\x01<script>"}})
	if got := rec.Header().Get("X-Request-ID"); got == "" || strings.ContainsAny(got, " <\x01") {
		t.Errorf("X-Request-ID = %q, want a generated one", got)
	}
}

func TestReadyz(t *testing.T) {
	h := newHarness(t)
	check := func(wantCode int, wantStatus string) {
		t.Helper()
		h.clock.Advance(healthTTL) // skip the cache
		rec := h.do(t, call{method: "GET", path: "/readyz"})
		var b readyBody
		if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil {
			t.Fatal(err)
		}
		if rec.Code != wantCode || b.Status != wantStatus {
			t.Errorf("readyz = %d %+v, want %d %s", rec.Code, b, wantCode, wantStatus)
		}
	}

	check(http.StatusOK, "ready")
	h.redisErr = errors.New("redis down")
	check(http.StatusOK, "degraded")
	h.pgErr = errors.New("pg down")
	check(http.StatusServiceUnavailable, "unavailable")
	h.pgErr, h.redisErr = nil, nil
	h.srv.drain.Store(true)
	check(http.StatusServiceUnavailable, "draining")
}

func TestReadyzCaches(t *testing.T) {
	h := newHarness(t)
	h.do(t, call{method: "GET", path: "/readyz"})
	h.pgErr = errors.New("pg down")
	// Within the TTL the cached "ready" is served.
	if rec := h.do(t, call{method: "GET", path: "/readyz"}); rec.Code != http.StatusOK {
		t.Errorf("within TTL: status %d, want cached 200", rec.Code)
	}
	h.clock.Advance(healthTTL)
	if rec := h.do(t, call{method: "GET", path: "/readyz"}); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("after TTL: status %d, want 503", rec.Code)
	}
}

func TestServeDrainsThenStops(t *testing.T) {
	h := newHarness(t)
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- h.srv.Serve(ctx, ln, 50*time.Millisecond) }()

	url := "http://" + ln.Addr().String() + "/healthz"
	waitOK := func() error {
		hr, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
		resp, err := http.DefaultClient.Do(hr)
		if err != nil {
			return err
		}
		return resp.Body.Close()
	}
	deadline := time.Now().Add(2 * time.Second)
	for waitOK() != nil {
		if time.Now().After(deadline) {
			t.Fatal("server never came up")
		}
		time.Sleep(10 * time.Millisecond)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve = %v, want nil after a clean shutdown", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after cancel")
	}
}
