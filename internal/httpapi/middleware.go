package httpapi

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"runtime/debug"
	"time"

	"github.com/zeayush/hotel-reservation-go/internal/booking"
	"github.com/zeayush/hotel-reservation-go/internal/domain"
	"github.com/zeayush/hotel-reservation-go/internal/platform/ids"
	"github.com/zeayush/hotel-reservation-go/internal/platform/logging"
)

// maxBodyBytes caps every request body (PLAN.md's bodies are small).
const maxBodyBytes = 64 << 10

type middleware func(http.Handler) http.Handler

// chain wraps h so that mws[0] is the outermost layer.
func chain(h http.Handler, mws ...middleware) http.Handler {
	for i := len(mws) - 1; i >= 0; i-- {
		h = mws[i](h)
	}
	return h
}

type ctxKey int

const routeInfoKey ctxKey = 0

// routeInfo carries per-request facts that inner layers learn and outer layers
// report. r.Pattern is set by the mux on the request it receives; middleware
// that calls r.WithContext hands the mux a copy, so the outer layers' r.Pattern
// stays empty. The outermost layer therefore puts a *routeInfo in the context,
// and the route wrapper every handler goes through fills it in. Everything runs
// on the request's goroutine, so no locking is needed.
type routeInfo struct {
	requestID string
	pattern   string
}

func infoFrom(ctx context.Context) *routeInfo {
	info, _ := ctx.Value(routeInfoKey).(*routeInfo)
	return info
}

// requestIDFrom returns the request's ID, or "" outside a request.
func requestIDFrom(ctx context.Context) string {
	if info := infoFrom(ctx); info != nil {
		return info.requestID
	}
	return ""
}

// route records the matched pattern ("GET /v1/hotels/{id}/availability") for
// logs and metrics, and caps the body.
func route(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if info := infoFrom(r.Context()); info != nil {
			info.pattern = r.Pattern
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
		h.ServeHTTP(w, r)
	})
}

// A caller-supplied request ID (nginx sets one) is reused only if it is short
// and plain, so nothing odd reaches logs or response headers.
var requestIDRe = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)

// observe is the outermost layer: it assigns the request ID, names the replica
// (X-Served-By, for the racer's table), and after the request writes one
// access-log line and records the metrics.
func observe(log *slog.Logger, m *metrics, gen ids.Gen, replica string) middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			id := r.Header.Get("X-Request-ID")
			if !requestIDRe.MatchString(id) {
				id = gen.New().String()
			}
			w.Header().Set("X-Request-ID", id)
			w.Header().Set("X-Served-By", replica)

			info := &routeInfo{requestID: id}
			sw := &statusWriter{ResponseWriter: w}
			next.ServeHTTP(sw, r.WithContext(context.WithValue(r.Context(), routeInfoKey, info)))

			status := sw.statusCode()
			elapsed := time.Since(start)
			pattern := info.pattern
			if pattern == "" {
				pattern = "unmatched"
			}
			m.observeRequest(pattern, status, elapsed)
			log.LogAttrs(r.Context(), levelFor(status), "request",
				slog.String("method", r.Method),
				slog.String("route", pattern),
				slog.Int("status", status),
				slog.Duration("duration", elapsed),
				slog.String(logging.KeyRequestID, id),
			)
		})
	}
}

func levelFor(status int) slog.Level {
	if status >= http.StatusInternalServerError {
		return slog.LevelWarn // the error itself is logged at Error by errorWriter
	}
	return slog.LevelInfo
}

// recoverPanics turns a handler panic into a logged error, a metric and a 500,
// never a crashed process. http.ErrAbortHandler is re-raised: it is how a
// handler deliberately aborts a response.
func recoverPanics(log *slog.Logger, m *metrics, ew *errorWriter) middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				rec := recover()
				if rec == nil {
					return
				}
				if err, ok := rec.(error); ok && errors.Is(err, http.ErrAbortHandler) {
					panic(rec)
				}
				m.panics.Inc()
				log.Error("panic in handler",
					slog.String(logging.KeyRequestID, requestIDFrom(r.Context())),
					slog.String("panic", fmt.Sprint(rec)),
					slog.String("stack", string(debug.Stack())),
				)
				if sw, ok := w.(*statusWriter); ok && sw.wroteHeader {
					return // too late for an error response
				}
				ew.write(w, r, errPanic)
			}()
			next.ServeHTTP(w, r)
		})
	}
}

// timeout gives the request context a deadline. Not http.TimeoutHandler (A15),
// which buffers the whole response and hides the handler's own errors: the
// store honours the context, and a deadline surfaces as 503.
func timeout(d time.Duration) middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx, cancel := context.WithTimeout(r.Context(), d)
			defer cancel()
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// requireAdmin admits a request only with the configured X-Admin-Key, compared
// in constant time. It's a stub for real operator auth (PLAN.md §11).
func requireAdmin(key string, ew *errorWriter) middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got := r.Header.Get("X-Admin-Key")
			if key == "" || subtle.ConstantTimeCompare([]byte(got), []byte(key)) != 1 {
				ew.write(w, r, errUnauthorized)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

const userKey ctxKey = 1

// userIDRe bounds the X-User-ID stub: printable ASCII without spaces, as a
// real auth layer's subject would be.
var userIDRe = regexp.MustCompile(`^[\x21-\x7E]{1,128}$`)

// requireUser is the guest-auth stub (PLAN.md §11): it trusts X-User-ID and
// puts it in the context. A real deployment replaces this with token checks;
// the handlers only ever read userFrom.
func requireUser(ew *errorWriter) middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id := r.Header.Get("X-User-ID")
			switch {
			case id == "":
				ew.write(w, r, errNoUser)
				return
			case !userIDRe.MatchString(id):
				ew.write(w, r, domain.Invalid("X-User-ID", "1 to 128 printable characters, no spaces"))
				return
			}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), userKey, id)))
		})
	}
}

// userFrom returns the X-User-ID requireUser accepted, or "".
func userFrom(ctx context.Context) string {
	id, _ := ctx.Value(userKey).(string)
	return id
}

// chaos puts the X-Chaos-Pause header (a Go duration, e.g. "6s") into the
// context for booking's A2 hook. With dev endpoints off, the header is
// ignored, not rejected: production must behave the same whatever a client
// sends.
func chaos(enabled bool, ew *errorWriter) middleware {
	return func(next http.Handler) http.Handler {
		if !enabled {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			v := r.Header.Get("X-Chaos-Pause")
			if v == "" {
				next.ServeHTTP(w, r)
				return
			}
			d, err := time.ParseDuration(v)
			if err != nil || d < 0 || d > booking.MaxChaosPause {
				ew.write(w, r, domain.Invalid("X-Chaos-Pause", "want a duration up to %s, e.g. 6s", booking.MaxChaosPause))
				return
			}
			next.ServeHTTP(w, r.WithContext(booking.WithChaosPause(r.Context(), d)))
		})
	}
}

// statusWriter records the status code. Unwrap lets http.ResponseController
// reach the underlying writer.
type statusWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (w *statusWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.status, w.wroteHeader = code, true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *statusWriter) statusCode() int {
	if !w.wroteHeader {
		return http.StatusOK // nothing written: net/http sends 200
	}
	return w.status
}
