package booking

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"
)

// MaxChaosPause bounds X-Chaos-Pause, so a typo can't park a connection for
// an hour.
const MaxChaosPause = 30 * time.Second

type chaosKey struct{}

// chaosPause is one request's simulated stop-the-world pause. It fires once
// per request, so the optimistic retry after a lock-path conflict doesn't
// pause again.
type chaosPause struct {
	d    time.Duration
	used atomic.Bool
}

// WithChaosPause asks the hold in ctx to sleep d between its inventory read
// and its conditional update (A2). httpapi sets it from the X-Chaos-Pause
// header, and only when dev endpoints are enabled; booking ignores it unless
// Config.Chaos is set too. d is capped at MaxChaosPause.
func WithChaosPause(ctx context.Context, d time.Duration) context.Context {
	if d <= 0 {
		return ctx
	}
	return context.WithValue(ctx, chaosKey{}, &chaosPause{d: min(d, MaxChaosPause)})
}

// pauseAfterRead simulates a GC pause: a plain time.Sleep that ignores ctx,
// because a paused process checks nothing. It is a no-op unless chaos is
// enabled and the request asked for it.
func (s *Service) pauseAfterRead(ctx context.Context) {
	if !s.cfg.Chaos {
		return
	}
	p, _ := ctx.Value(chaosKey{}).(*chaosPause)
	if p == nil || !p.used.CompareAndSwap(false, true) {
		return
	}
	s.m.chaosPause()
	s.log.WarnContext(ctx, "chaos: pausing between inventory read and update", slog.Duration("pause", p.d))
	time.Sleep(p.d)
}
