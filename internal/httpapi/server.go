// Package httpapi is the REST API (IMPLEMENTATION_PLAN.md §10): routing,
// middleware, JSON DTOs and the single error-to-status mapping. Handlers
// decode, call one service method, and encode; they hold no business rules and
// never import the store.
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

	"github.com/zeayush/hotel-reservation-go/internal/platform/clock"
	"github.com/zeayush/hotel-reservation-go/internal/platform/ids"
)

// Server settings (N10).
const (
	readHeaderTimeout = 5 * time.Second
	readTimeout       = 10 * time.Second
	writeTimeout      = 15 * time.Second
	idleTimeout       = 60 * time.Second
	maxHeaderBytes    = 16 << 10
	// shutdownTimeout bounds how long in-flight requests get after the drain.
	shutdownTimeout = 15 * time.Second
)

// Deps are the Server's collaborators. Log, Catalog, Rates, Inventory,
// Booking, PingPostgres and AdminKey are required.
type Deps struct {
	Log   *slog.Logger
	Clock clock.Clock // default clock.Real
	IDs   ids.Gen     // request IDs; default ids.V7

	Catalog   Catalog
	Rates     Rates
	Inventory Inventory
	Booking   Booking
	Waitlist  Waitlist

	PingPostgres PingFunc
	PingRedis    PingFunc // nil: Redis not configured, never "degraded"

	// FakeCheckout mounts POST /v1/dev/fake-checkout/{order_id}. Set it only
	// with ENABLE_DEV_ENDPOINTS; nil leaves the route out.
	FakeCheckout FakeCheckoutFunc

	AdminKey       string
	RequestTimeout time.Duration // default 10s
}

// Server is the API's HTTP handler plus its lifecycle.
type Server struct {
	log     *slog.Logger
	handler http.Handler
	drain   atomic.Bool
}

type handlers struct {
	catalog      Catalog
	rates        Rates
	inv          Inventory
	booking      Booking
	waitlist     Waitlist
	fakeCheckout FakeCheckoutFunc
	health       *health
	errs         *errorWriter
	draining     func() bool
}

// New builds the Server. It panics on a missing required dependency: that is
// a wiring bug in main.
func New(d Deps) *Server {
	switch {
	case d.Log == nil, d.Catalog == nil, d.Rates == nil, d.Inventory == nil, d.Booking == nil, d.Waitlist == nil,
		d.PingPostgres == nil:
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
	ew := &errorWriter{log: d.Log}
	h := &handlers{
		catalog:      d.Catalog,
		rates:        d.Rates,
		inv:          d.Inventory,
		booking:      d.Booking,
		waitlist:     d.Waitlist,
		fakeCheckout: d.FakeCheckout,
		health:       newHealth(d.PingPostgres, d.PingRedis, d.Clock),
		errs:         ew,
		draining:     s.drain.Load,
	}

	mux := http.NewServeMux()
	handle := func(pattern string, fn http.HandlerFunc, mws ...middleware) {
		mux.Handle(pattern, route(chain(fn, mws...)))
	}
	admin := requireAdmin(d.AdminKey, ew)
	user := requireUser(ew)

	handle("GET /healthz", h.healthz)
	handle("GET /readyz", h.readyz)

	// Admin: the book's hotel management (F5, F7, F8) and the curriculum's
	// slots (F4).
	handle("POST /v1/hotels", h.createHotel, admin)
	handle("GET /v1/hotels", h.listHotels, admin)
	handle("GET /v1/hotels/{hotelID}", h.getHotel, admin)
	handle("PUT /v1/hotels/{hotelID}", h.updateHotel, admin)
	handle("DELETE /v1/hotels/{hotelID}", h.deleteHotel, admin)

	handle("POST /v1/hotels/{hotelID}/room-types", h.createRoomType, admin)
	handle("GET /v1/hotels/{hotelID}/room-types", h.listRoomTypes, admin)
	handle("GET /v1/room-types/{roomTypeID}", h.getRoomType, admin)
	handle("PUT /v1/room-types/{roomTypeID}", h.updateRoomType, admin)
	handle("DELETE /v1/room-types/{roomTypeID}", h.deleteRoomType, admin)

	handle("POST /v1/hotels/{hotelID}/rooms", h.createRoom, admin)
	handle("GET /v1/hotels/{hotelID}/rooms", h.listRooms, admin)
	handle("GET /v1/rooms/{roomID}", h.getRoom, admin)
	handle("PUT /v1/rooms/{roomID}", h.updateRoom, admin)
	handle("DELETE /v1/rooms/{roomID}", h.deleteRoom, admin)

	handle("PUT /v1/room-types/{roomTypeID}/rates", h.setRates, admin)
	handle("GET /v1/room-types/{roomTypeID}/rates", h.getRates, admin)
	handle("POST /v1/room-types/{roomTypeID}/slots", h.createSlots, admin)
	handle("PATCH /v1/room-types/{roomTypeID}/slots/{date}", h.patchSlot, admin)
	handle("DELETE /v1/admin/reservations/{id}", h.staffCancel, admin)

	// Guest.
	handle("GET /v1/hotels/{hotelID}/availability", h.availability)
	handle("POST /v1/reservations", h.createReservation, user)
	handle("GET /v1/reservations", h.listReservations, user)
	handle("GET /v1/reservations/{id}", h.getReservation, user)
	handle("DELETE /v1/reservations/{id}", h.cancelReservation, user)
	handle("POST /v1/reservations/{id}/payment-order", h.createPaymentOrder, user)
	handle("POST /v1/reservations/{id}/payment", h.pay, user)
	handle("POST /v1/waitlist", h.joinWaitlist, user)
	handle("GET /v1/waitlist/{id}", h.getWaitlistEntry, user)
	handle("DELETE /v1/waitlist/{id}", h.leaveWaitlist, user)

	// Development only: the fake provider's checkout page (§6.2).
	if d.FakeCheckout != nil {
		handle("POST /v1/dev/fake-checkout/{orderID}", h.fakeCheckoutPay)
	}

	// Unmatched requests get the JSON envelope too, not the mux's plain-text
	// "404 page not found". The cost: a wrong method on a known path is a 404
	// NOT_FOUND here, not a 405, because this pattern matches every method.
	handle("/", func(w http.ResponseWriter, r *http.Request) {
		ew.write(w, r, errNoRoute)
	})

	s.handler = chain(mux,
		observe(d.Log, d.IDs),
		recoverPanics(d.Log, ew),
		timeout(d.RequestTimeout),
	)
	return s
}

// Handler returns the root handler, for tests (httptest.NewServer).
func (s *Server) Handler() http.Handler { return s.handler }

// Run serves on addr until ctx is cancelled, then shuts down (N10): /readyz
// reports 503 for drain so a load balancer stops routing here, then in-flight
// requests get up to 15s to finish. It returns nil after a clean shutdown.
func (s *Server) Run(ctx context.Context, addr string, drain time.Duration) error {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", addr)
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
