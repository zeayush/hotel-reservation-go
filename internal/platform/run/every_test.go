package run

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func discard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestEvery_RunsOnEachTickAndStopsOnCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var n atomic.Int32
		done := make(chan error, 1)
		go func() {
			done <- Every(ctx, "test", time.Second, discard(), func(context.Context) error {
				n.Add(1)
				return nil
			})
		}()

		// Jitter < 1s, then one run per second: after 3.5s there have been 3 or 4.
		time.Sleep(3500 * time.Millisecond)
		synctest.Wait()
		if got := n.Load(); got < 3 || got > 4 {
			t.Errorf("runs after 3.5s = %d, want 3 or 4", got)
		}
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Every returned %v", err)
		}
	})
}

func TestEvery_ErrorsAndPanicsAreLoggedNotFatal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var buf bytes.Buffer // written only by the loop; read after it returns
		log := slog.New(slog.NewTextHandler(&buf, nil))
		var n atomic.Int32
		done := make(chan error, 1)
		go func() {
			done <- Every(ctx, "flaky", time.Second, log, func(context.Context) error {
				switch n.Add(1) {
				case 1:
					return errors.New("boom")
				case 2:
					panic("kaboom")
				}
				return nil
			})
		}()

		time.Sleep(3500 * time.Millisecond)
		synctest.Wait()
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Every = %v, want nil after a cancel", err)
		}
		out := buf.String()
		if got := strings.Count(out, "job run failed"); got != 2 {
			t.Errorf("logged %d failures, want 2:\n%s", got, out)
		}
		if !strings.Contains(out, "boom") || !strings.Contains(out, "kaboom") || !strings.Contains(out, "job=flaky") {
			t.Errorf("log is missing the error, the panic or the job name:\n%s", out)
		}
		if n.Load() < 3 {
			t.Errorf("the loop stopped after a failure: %d runs", n.Load())
		}
	})
}

func TestEvery_RejectsNonPositiveInterval(t *testing.T) {
	t.Parallel()
	err := Every(t.Context(), "bad", 0, discard(), func(context.Context) error { return nil })
	if err == nil {
		t.Error("want an error")
	}
}
