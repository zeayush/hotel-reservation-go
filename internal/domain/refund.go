package domain

// RefundStatus is a refund's state (IMPLEMENTATION_PLAN.md A8):
//
//	PENDING ──claim──► SUBMITTING ──PSP accepted──► PROCESSING ──webhook──► SUCCEEDED
//	   ▲                  │
//	   └── retryable ─────┘          any non-final ──permanent / gave up──► FAILED
//
// FAILED is terminal only; a refund that will be retried is PENDING.
type RefundStatus string

// Refund statuses. The values match the Postgres enum.
const (
	RefundPending    RefundStatus = "PENDING"
	RefundSubmitting RefundStatus = "SUBMITTING"
	RefundProcessing RefundStatus = "PROCESSING"
	RefundSucceeded  RefundStatus = "SUCCEEDED"
	RefundFailed     RefundStatus = "FAILED"
)

// Active reports whether the system still owes work on the refund.
func (s RefundStatus) Active() bool {
	switch s {
	case RefundPending, RefundSubmitting, RefundProcessing:
		return true
	case RefundSucceeded, RefundFailed:
		return false
	}
	return false
}

// RefundKind says who decided the refund (A5).
type RefundKind string

// Refund kinds.
const (
	// RefundKindPolicy comes from a cancellation, through the room type's policy.
	RefundKindPolicy RefundKind = "policy"
	// RefundKindSystem is the hotel's own decision (a payment that confirmed
	// nothing); it bypasses the policy and refunds in full.
	RefundKindSystem RefundKind = "system"
)
