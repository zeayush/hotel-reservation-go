package notify

import (
	"context"
	"errors"
	"sync"
)

// errInjected is what Recording returns for a failure a test asked for.
var errInjected = errors.New("notify: injected failure")

// Recording keeps every message it is sent, for tests. It can be told to
// fail the next sends. It is safe for concurrent use.
type Recording struct {
	mu        sync.Mutex
	sent      []Message
	fail      int
	permanent bool
}

// NewRecording returns an empty Recording.
func NewRecording() *Recording { return &Recording{} }

// FailNext makes the next n sends fail; permanently (ErrPermanent) or not.
func (r *Recording) FailNext(n int, permanent bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.fail, r.permanent = n, permanent
}

// Send implements Notifier.
func (r *Recording) Send(_ context.Context, m Message) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fail > 0 {
		r.fail--
		if r.permanent {
			return "", errors.Join(ErrPermanent, errInjected)
		}
		return "", errInjected
	}
	r.sent = append(r.sent, m)
	return "rec:" + m.ID.String(), nil
}

// Sent returns the messages sent so far, oldest first.
func (r *Recording) Sent() []Message {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Message(nil), r.sent...)
}

// Kind returns the messages of one kind, oldest first.
func (r *Recording) Kind(kind string) []Message {
	var out []Message
	for _, m := range r.Sent() {
		if m.Kind == kind {
			out = append(out, m)
		}
	}
	return out
}

var _ Notifier = (*Recording)(nil)
