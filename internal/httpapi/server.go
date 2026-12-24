// Package httpapi is the REST API (PLAN.md §11): routing, middleware, JSON
// DTOs and the single error-to-status mapping. Handlers decode, call one
// service method, and encode; they hold no business rules and never import the
// store.
package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/zeayush/hotel-reservation-go/internal/platform/clock"
	"github.com/zeayush/hotel-reservation-go/internal/platform/ids"
)

// Server settings (A15).
const (
	readHeaderTimeout = 5 * time.Second
	readTimeout       = 10 * time.Second
	writeTimeout      = 15 * time.Second
	idleTimeout       = 60 * time.Second
	maxHeaderBytes    = 16 << 10
	// shutdownTimeout bounds how long in-flight requests get after the drain.
	shutdownTimeout = 15 * time.Second
)

// Deps are the Server's collaborators. Log, Registry, Inventory, Booking,
// PingPostgres and AdminKey are required.
type Deps struct {
	Log      *slog.Logger
	Registry interface {
		prometheus.Registerer
		prometheus.Gatherer
	}
	Clock clock.Clock // default clock.Real
	IDs   ids.Gen     // request IDs; default ids.V7

	Inventory Inventory
	Booking   Booking

	PingPostgres PingFunc
	PingRedis    PingFunc // nil: Redis not configured, never "degraded"

	AdminKey       string
	Replica        string        // X-Served-By
	RequestTimeout time.Duration // default 10s
	// DevEndpoints enables dev-only inputs: the X-Chaos-Pause header (A2).
	DevEndpoints bool
}

// Server is the API's HTTP handler plus its lifecycle.
type Server struct {
	log     *slog.Logger
	handler http.Handler
	drain   atomic.Bool
}

type handlers struct {
	inv      Inventory
	booking  Booking
	health   *health
	errs     *errorWriter
	draining func() bool
}

// New builds the Server. It panics on a missing required dependency: that is
// a wiring bug in main.
func New(d Deps) *Server {
	switch {
	case d.Log == nil, d.Registry == nil, d.Inventory == nil, d.Booking == nil, d.PingPostgres == nil:
		panic("httpapi.New: missing dependency")
	case d.AdminKey == "":
		panic("httpapi.New: empty admin key")
	}
	if d.Clock == nil {
		d.Clock = clock.Real{}
	}
	if d.IDs == nil {
		d.IDs = ids.V7{}
	}
	if d.RequestTimeout <= 0 {
		d.RequestTimeout = 10 * time.Second
	}

	s := &Server{log: d.Log}
	m := newMetrics(d.Registry)
	ew := &errorWriter{log: d.Log}
	h := &handlers{
		inv:      d.Inventory,
		booking:  d.Booking,
		health:   newHealth(d.PingPostgres, d.PingRedis, d.Clock),
		errs:     ew,
		draining: s.drain.Load,
	}

	mux := http.NewServeMux()
	handle := func(pattern string, fn http.HandlerFunc, mws ...middleware) {
		mux.Handle(pattern, route(chain(fn, mws...)))
	}
	admin := requireAdmin(d.AdminKey, ew)
	user := requireUser(ew)

	handle("GET /healthz", h.healthz)
	handle("GET /readyz", h.readyz)
	mux.Handle("GET /metrics", route(promhttp.HandlerFor(d.Registry, promhttp.HandlerOpts{})))

	// Admin (PLAN.md §11).
	handle("POST /v1/hotels", h.createHotel, admin)
	handle("POST /v1/hotels/{hotelID}/room-types", h.createRoomType, admin)
	handle("POST /v1/room-types/{roomTypeID}/slots", h.createSlots, admin)
	handle("PATCH /v1/room-types/{roomTypeID}/slots/{date}", h.patchSlot, admin)

	// Guest.
	handle("GET /v1/hotels/{hotelID}/availability", h.availability)
	handle("POST /v1/reservations", h.createReservation, user, chaos(d.DevEndpoints, ew))
	handle("GET /v1/reservations", h.listReservations, user)
	handle("GET /v1/reservations/{id}", h.getReservation, user)
	// TODO(booking/cancel.go, Day 5): POST /v1/reservations/{id}/cancel.

	// Unmatched requests get the JSON envelope too, not the mux's plain-text
	// "404 page not found". The cost: a wrong method on a known path is a 404
	// NOT_FOUND here, not a 405, because this pattern matches every method.
	handle("/", func(w http.ResponseWriter, r *http.Request) {
		ew.write(w, r, errNoRoute)
	})

	s.handler = chain(mux,
		observe(d.Log, m, d.IDs, d.Replica),
		recoverPanics(d.Log, m, ew),
		timeout(d.RequestTimeout),
	)
	return s
}

// Handler returns the root handler, for tests (httptest.NewServer).
func (s *Server) Handler() http.Handler { return s.handler }

// Run serves on addr until ctx is cancelled, then shuts down per A15: /readyz
// reports 503 for drain so nginx stops routing here, then in-flight requests
// get up to 15s to finish. It returns nil after a clean shutdown.
func (s *Server) Run(ctx context.Context, addr string, drain time.Duration) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", addr, err)
	}
	return s.Serve(ctx, ln, drain)
}

// Serve is Run on an existing listener (tests pass one on 127.0.0.1:0).
func (s *Server) Serve(ctx context.Context, ln net.Listener, drain time.Duration) error {
	srv := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
		ErrorLog:          slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
		// Request contexts outlive ctx: shutdown is the drain below, not a
		// cancellation of every in-flight request.
		BaseContext: func(net.Listener) context.Context { return context.WithoutCancel(ctx) },
	}

	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	s.log.Info("http server listening", slog.String("addr", ln.Addr().String()))

	select {
	case err := <-errc:
		return fmt.Errorf("http server: %w", err)
	case <-ctx.Done():
	}

	s.drain.Store(true)
	s.log.Info("draining", slog.Duration("for", drain))
	select {
	case <-time.After(drain):
	case err := <-errc:
		return fmt.Errorf("http server: %w", err)
	}

	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil {
		return fmt.Errorf("http shutdown: %w", err)
	}
	if err := <-errc; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("http server: %w", err)
	}
	s.log.Info("http server stopped")
	return nil
}
