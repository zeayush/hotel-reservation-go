package httpapi

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/zeayush/hotel-reservation-go/internal/platform/clock"
)

const (
	// pingTimeout bounds each dependency check, so /readyz answers quickly even
	// when a dependency hangs.
	pingTimeout = 500 * time.Millisecond
	// healthTTL caches the result, so frequent nginx polling doesn't turn
	// /readyz into a load test of Postgres and Redis.
	healthTTL = time.Second
)

// readyBody is the /readyz response:
//
//	{"status":"ready"}                              200
//	{"status":"degraded","degraded":["redis"]}      200: bookings fall back to optimistic locking
//	{"status":"unavailable","down":["postgres"]}    503
//	{"status":"draining"}                           503: shutting down
type readyBody struct {
	Status   string   `json:"status"`
	Degraded []string `json:"degraded,omitempty"`
	Down     []string `json:"down,omitempty"`
}

// health pings the dependencies at most once per healthTTL.
type health struct {
	pg, redis PingFunc // redis may be nil
	clock     clock.Clock

	mu   sync.Mutex
	at   time.Time
	last readyBody
}

func newHealth(pg, redis PingFunc, c clock.Clock) *health {
	return &health{pg: pg, redis: redis, clock: c}
}

func (h *health) check(ctx context.Context) readyBody {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.clock.Now()
	if !h.at.IsZero() && now.Sub(h.at) < healthTTL {
		return h.last
	}
	// The result is shared, so it must not depend on this caller's context:
	// a client that hangs up mustn't cache "down" for everyone.
	ctx = context.WithoutCancel(ctx)
	var pgErr, redisErr error
	var wg sync.WaitGroup
	wg.Go(func() { pgErr = ping(ctx, h.pg) })
	if h.redis != nil {
		wg.Go(func() { redisErr = ping(ctx, h.redis) })
	}
	wg.Wait()

	body := readyBody{Status: "ready"}
	switch {
	case pgErr != nil:
		body = readyBody{Status: "unavailable", Down: []string{"postgres"}}
	case redisErr != nil:
		// cmd/api's PingRedis also fails while the lock breaker isn't closed.
		body = readyBody{Status: "degraded", Degraded: []string{"redis"}}
	}
	h.at, h.last = now, body
	return body
}

func ping(ctx context.Context, fn PingFunc) error {
	ctx, cancel := context.WithTimeout(ctx, pingTimeout)
	defer cancel()
	return fn(ctx)
}

// healthz reports that the process is alive. Always 200.
func (h *handlers) healthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, readyBody{Status: "ok"})
}

// readyz reports whether this replica should receive traffic. Redis down is
// still 200: bookings fall back to optimistic locking without it (PLAN.md §5),
// so nginx should keep the replica in rotation.
func (h *handlers) readyz(w http.ResponseWriter, r *http.Request) {
	if h.draining() {
		writeJSON(w, http.StatusServiceUnavailable, readyBody{Status: "draining"})
		return
	}
	body := h.health.check(r.Context())
	status := http.StatusOK
	if body.Status == "unavailable" {
		status = http.StatusServiceUnavailable
	}
	writeJSON(w, status, body)
}
