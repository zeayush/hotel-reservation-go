// Package run holds the helper every background job uses: expiry, refunds,
// reminders, the waitlist pass, the inventory window and the archive.
package run

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"runtime/debug"
	"time"
)

// Every runs fn every interval until ctx is done, then returns nil.
//
// The first run starts after a random delay in [0, interval), so processes that
// start together don't run in lockstep. An error or a panic from fn is logged
// and the loop carries on: a background job must never crash the process or
// stop silently. Failures caused by ctx being cancelled (shutdown) are not
// logged.
//
// If fn takes longer than interval, the ticker drops the missed ticks rather than
// queueing them, so runs never overlap and a slow iteration is followed by at
// most one immediate run.
func Every(ctx context.Context, name string, interval time.Duration, log *slog.Logger, fn func(context.Context) error) error {
	if interval <= 0 {
		return fmt.Errorf("run.Every(%s): interval must be positive, got %s", name, interval)
	}
	log = log.With("job", name)

	jitter := time.NewTimer(rand.N(interval)) //nolint:gosec // scheduling jitter, not security
	defer jitter.Stop()
	select {
	case <-ctx.Done():
		return nil
	case <-jitter.C:
	}

	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		start := time.Now()
		if err := safe(ctx, fn); err != nil && ctx.Err() == nil {
			log.Error("job run failed", slog.String("err", err.Error()),
				slog.Duration("took", time.Since(start)))
		}

		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// safe calls fn and converts a panic into an error carrying the stack.
func safe(ctx context.Context, fn func(context.Context) error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v\n%s", r, debug.Stack())
		}
	}()
	return fn(ctx)
}
