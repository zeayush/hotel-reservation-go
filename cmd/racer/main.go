// Command racer is the demo (IMPLEMENTATION_PLAN.md §13, F25): it seeds one
// room type through the admin API, fires N booking requests at the API at the
// same instant, prints who won, and runs the invariant check.
//
//	go run ./cmd/racer --n 2                                    # make demo: exactly one wins
//	go run ./cmd/racer --n 500 --inventory 10                   # make demo-storm: exactly 10
//	go run ./cmd/racer --n 500 --inventory 10 --overbooking 10  # exactly 11
//
// Overbooking defaults to 0, so the room count is the answer. Exit status: 0
// if exactly min(n, capacity) requests held a room and the invariant check
// found nothing; 1 otherwise; 2 for bad flags or a failed setup.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	_ "time/tzdata" // Asia/Kolkata without system zoneinfo

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/invariant"
)

type options struct {
	url, adminKey, db, invariantPath             string
	n, inventory, overbooking, nights, daysAhead int
	timeout                                      time.Duration
	strict                                       bool
}

func main() { os.Exit(run()) }

func run() int {
	o := parseFlags()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	client := newClient(o.n, o.timeout)
	seeded, err := seed(ctx, client, o)
	if err != nil {
		fmt.Fprintln(os.Stderr, "racer: seed:", err)
		return 2
	}
	capacity := domain.Capacity(o.inventory, o.overbooking)
	fmt.Printf("→ seeded hotel %q, room type %q (id %d): %d room(s) +%d%% overbooking on %s for %d night(s)\n",
		"Demo Inn", "Deluxe", seeded.roomTypeID, o.inventory, o.overbooking, seeded.checkIn, o.nights)

	warmUp(ctx, client, o)
	fmt.Printf("→ firing %d requests simultaneously at %s\n\n", o.n, o.url)
	results := fire(ctx, client, o, seeded)
	ok := report(results, capacity)

	violations, err := checkInvariant(ctx, o)
	if err != nil {
		fmt.Fprintln(os.Stderr, "racer: invariant check:", err)
		return 2
	}
	printInvariant(violations)

	want := min(o.n, capacity)
	switch {
	case len(violations) > 0:
		return 1
	case o.strict && ok != want:
		fmt.Println(red(fmt.Sprintf("  %d request(s) held a room; want exactly %d", ok, want)))
		return 1
	}
	return 0
}

func parseFlags() options {
	var o options
	flag.StringVar(&o.url, "url", envOr("RACER_URL", "http://localhost:8081"), "API base URL")
	flag.StringVar(&o.adminKey, "admin-key", envOr("ADMIN_API_KEY", "dev-admin-key-change-me"), "X-Admin-Key for seeding")
	flag.StringVar(&o.db, "db", envOr("SHARD_URLS", envOr("DATABASE_URL", "postgres://hotel:hotel@localhost:5433/hotel?sslmode=disable")),
		"Postgres URLs for the invariant check, comma-separated: every shard (§9)")
	flag.StringVar(&o.invariantPath, "invariant", "scripts/invariant_check.sql", "invariant check SQL")
	flag.IntVar(&o.n, "n", 2, "simultaneous requests")
	flag.IntVar(&o.inventory, "inventory", 1, "rooms per night")
	flag.IntVar(&o.overbooking, "overbooking", 0, "the hotel's overbooking percentage (the book's default is 10)")
	flag.IntVar(&o.nights, "nights", 1, "nights per stay")
	flag.IntVar(&o.daysAhead, "days-ahead", 30, "check-in this many days after today (hotel time)")
	flag.DurationVar(&o.timeout, "timeout", 30*time.Second, "per-request timeout")
	flag.BoolVar(&o.strict, "strict", true, "fail unless exactly min(n, capacity) requests hold a room")
	flag.Parse()
	if o.n < 1 || o.inventory < 0 || o.overbooking < 0 || o.overbooking > 100 || o.nights < 1 || o.nights > 30 || o.daysAhead < 0 {
		fmt.Fprintln(os.Stderr, "racer: want --n >= 1, --inventory >= 0, --overbooking 0..100, --nights 1..30, --days-ahead >= 0")
		os.Exit(2)
	}
	return o
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// newClient keeps a connection per request open, so the requests leave
// together: with connection setup in the way they'd spread out and there'd be
// no race to show.
func newClient(n int, timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			MaxIdleConns:        n + 10,
			MaxIdleConnsPerHost: n + 10,
			IdleConnTimeout:     2 * time.Minute,
		},
	}
}

type seeded struct {
	roomTypeID        int64
	checkIn, checkOut string
	run               string // makes user IDs and keys unique per run
}

// seed creates the hotel, room type and slots through the admin API, not SQL,
// so the demo exercises the API. Each run gets a fresh room type.
func seed(ctx context.Context, c *http.Client, o options) (seeded, error) {
	loc, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		return seeded{}, err
	}
	in := time.Now().In(loc).AddDate(0, 0, o.daysAhead)
	s := seeded{
		checkIn:  in.Format(time.DateOnly),
		checkOut: in.AddDate(0, 0, o.nights).Format(time.DateOnly),
		run:      randomHex(4),
	}
	admin := map[string]string{"X-Admin-Key": o.adminKey}

	var hotel struct{ ID int64 }
	if err := call(ctx, c, http.MethodPost, o.url+"/v1/hotels", admin,
		map[string]any{"name": "Demo Inn", "timezone": "Asia/Kolkata", "overbooking_pct": o.overbooking},
		http.StatusCreated, &hotel); err != nil {
		return seeded{}, fmt.Errorf("create hotel: %w", err)
	}
	var rt struct{ ID int64 }
	if err := call(ctx, c, http.MethodPost, fmt.Sprintf("%s/v1/hotels/%d/room-types", o.url, hotel.ID), admin,
		map[string]any{"name": "Deluxe", "price_paise": 600_000}, http.StatusCreated, &rt); err != nil {
		return seeded{}, fmt.Errorf("create room type: %w", err)
	}
	last := in.AddDate(0, 0, o.nights-1).Format(time.DateOnly)
	if err := call(ctx, c, http.MethodPost, fmt.Sprintf("%s/v1/room-types/%d/slots", o.url, rt.ID), admin,
		map[string]any{"from": s.checkIn, "to": last, "total_inventory": o.inventory}, http.StatusOK, nil); err != nil {
		return seeded{}, fmt.Errorf("create slots: %w", err)
	}
	s.roomTypeID = rt.ID
	return s, nil
}

// call sends a JSON request and decodes a JSON response with the wanted status.
func call(ctx context.Context, c *http.Client, method, url string, hdr map[string]string, body any, want int, out any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != want {
		return fmt.Errorf("%s %s: status %d: %s", method, url, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// warmUp opens one keep-alive connection per request before the race.
func warmUp(ctx context.Context, c *http.Client, o options) {
	var wg sync.WaitGroup
	for range o.n {
		wg.Go(func() {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, o.url+"/healthz", nil)
			if err != nil {
				return
			}
			if resp, err := c.Do(req); err == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
		})
	}
	wg.Wait()
}

type result struct {
	i       int
	status  int
	outcome string // HELD, REPLAYED, or the error code
	latency time.Duration
}

// fire builds every request first, parks each goroutine on one barrier, then
// releases them together with close(start).
func fire(ctx context.Context, c *http.Client, o options, s seeded) []result {
	results := make([]result, o.n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range o.n {
		req := bookingRequest(ctx, o, s, i)
		wg.Go(func() {
			<-start
			results[i] = send(c, req, i)
		})
	}
	close(start)
	wg.Wait()
	return results
}

func bookingRequest(ctx context.Context, o options, s seeded, i int) *http.Request {
	body, _ := json.Marshal(map[string]any{
		"room_type_id": s.roomTypeID,
		"check_in":     s.checkIn,
		"check_out":    s.checkOut,
		"rooms":        1,
		"guest":        map[string]string{"name": fmt.Sprintf("Racer Guest %d", i+1)},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.url+"/v1/reservations", bytes.NewReader(body))
	if err != nil {
		panic(err) // the URL was already used to seed
	}
	req.Header.Set("Content-Type", "application/json")
	// Distinct per request: with one key, N2 would make them one reservation
	// (correct, but not the demo).
	req.Header.Set("X-User-ID", fmt.Sprintf("racer-%s-%d", s.run, i+1))
	req.Header.Set("Idempotency-Key", fmt.Sprintf("racer-%s-%d", s.run, i+1))
	return req
}

func send(c *http.Client, req *http.Request, i int) result {
	t0 := time.Now()
	resp, err := c.Do(req)
	r := result{i: i + 1, latency: time.Since(t0)}
	if err != nil {
		r.outcome = "ERROR"
		return r
	}
	defer func() { _ = resp.Body.Close() }()
	r.status = resp.StatusCode
	switch resp.StatusCode {
	case http.StatusCreated:
		r.outcome = "HELD"
	case http.StatusOK:
		r.outcome = "REPLAYED"
	default:
		var body struct {
			Error struct{ Code string } `json:"error"`
		}
		if json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&body) == nil && body.Error.Code != "" {
			r.outcome = body.Error.Code
		} else {
			r.outcome = "HTTP_" + http.StatusText(resp.StatusCode)
		}
	}
	return r
}

// report prints the table (every request up to 20, then only the totals) and
// returns how many requests held a room.
func report(results []result, capacity int) int {
	if len(results) <= 20 {
		fmt.Printf("  %-8s %-7s %-14s %s\n", "REQUEST", "STATUS", "RESULT", "LATENCY")
		for _, r := range results {
			fmt.Printf("  #%-7d %-7d %-14s %s\n", r.i, r.status, r.outcome, r.latency.Round(time.Millisecond))
		}
	}

	counts := map[string]int{}
	var lat []time.Duration
	for _, r := range results {
		counts[r.outcome]++
		lat = append(lat, r.latency)
	}
	slices.Sort(lat)
	if len(results) > 20 {
		fmt.Printf("  results: %s\n", formatCounts(counts))
	}
	fmt.Println("  " + strings.Repeat("─", 58))
	fmt.Printf("  held: %d   sold_out: %d   slot_busy: %d   other: %d   (capacity: %d)\n",
		counts["HELD"], counts["SOLD_OUT"], counts["SLOT_BUSY"],
		len(results)-counts["HELD"]-counts["SOLD_OUT"]-counts["SLOT_BUSY"], capacity)
	fmt.Printf("  latency p50 %s   p99 %s\n", pct(lat, 50), pct(lat, 99))
	return counts["HELD"]
}

func checkInvariant(ctx context.Context, o options) ([]invariant.Violation, error) {
	view, err := invariant.Load(o.invariantPath)
	if err != nil {
		return nil, err
	}
	var all []invariant.Violation
	for k, url := range strings.Split(o.db, ",") {
		v, err := checkShard(ctx, strings.TrimSpace(url), view)
		if err != nil {
			return nil, fmt.Errorf("shard %d: %w", k, err)
		}
		all = append(all, v...)
	}
	return all, nil
}

func checkShard(ctx context.Context, url, view string) ([]invariant.Violation, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, err
	}
	defer pool.Close()
	return invariant.Check(ctx, pool, view)
}

func printInvariant(v []invariant.Violation) {
	if len(v) == 0 {
		fmt.Println(green("  invariant check: ✅ 0 violations"))
		return
	}
	fmt.Println(red(fmt.Sprintf("  invariant check: ❌ %d violation(s): rooms double-booked", len(v))))
	for _, x := range v {
		fmt.Println(red("    " + x.String()))
	}
}

func pct(sorted []time.Duration, p int) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	i := min(len(sorted)-1, (len(sorted)*p+99)/100-1)
	return sorted[max(i, 0)].Round(time.Millisecond)
}

func formatCounts(m map[string]int) string {
	parts := make([]string, 0, len(m))
	for _, k := range sortedKeys(m) {
		parts = append(parts, fmt.Sprintf("%s %d", k, m[k]))
	}
	return strings.Join(parts, ", ")
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Colours, unless NO_COLOR is set (https://no-color.org).
func green(s string) string { return colour("32", s) }
func red(s string) string   { return colour("31", s) }

func colour(code, s string) string {
	if os.Getenv("NO_COLOR") != "" {
		return s
	}
	return "\033[" + code + "m" + s + "\033[0m"
}
