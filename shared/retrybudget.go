package shared

import (
	"context"
	"sync"
)

// Default retry budget parameters: 20 retries can be spent back to back, after
// which one retry is earned back for every 5 calls that succeed.
const (
	DefaultRetryBudgetCapacity      = 100
	DefaultRetryBudgetRetryCost     = 5
	DefaultRetryBudgetSuccessRefund = 1
)

// RetryBudget limits how many in-call retries a client may spend, across all
// calls sharing it. Each retry costs RetryCost tokens and each successful call
// returns SuccessRefund tokens, up to Capacity. When the budget is empty,
// retries are skipped and the last response is returned to the caller.
//
// This keeps retries a bounded fraction of the traffic while the backend is
// failing, instead of multiplying the load by the number of retries.
//
// A nil *RetryBudget allows every retry. It is safe for concurrent use.
type RetryBudget struct {
	mu            sync.Mutex
	capacity      float64
	tokens        float64
	retryCost     float64
	successRefund float64
}

// NewRetryBudget returns a full retry budget. Non-positive values are replaced
// by the defaults.
func NewRetryBudget(capacity, retryCost, successRefund float64) *RetryBudget {
	if capacity <= 0 {
		capacity = DefaultRetryBudgetCapacity
	}
	if retryCost <= 0 {
		retryCost = DefaultRetryBudgetRetryCost
	}
	if successRefund <= 0 {
		successRefund = DefaultRetryBudgetSuccessRefund
	}
	return &RetryBudget{capacity: capacity, tokens: capacity, retryCost: retryCost, successRefund: successRefund}
}

// NewDefaultRetryBudget returns a full retry budget with the default parameters.
func NewDefaultRetryBudget() *RetryBudget {
	return NewRetryBudget(DefaultRetryBudgetCapacity, DefaultRetryBudgetRetryCost, DefaultRetryBudgetSuccessRefund)
}

// TryAcquire takes the cost of one retry from the budget and reports whether
// the retry may go ahead.
func (b *RetryBudget) TryAcquire() bool {
	if b == nil {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.tokens < b.retryCost {
		return false
	}
	b.tokens -= b.retryCost
	return true
}

// OnSuccess returns tokens to the budget after a successful call.
func (b *RetryBudget) OnSuccess() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.tokens = min(b.capacity, b.tokens+b.successRefund)
}

// Tokens returns the tokens currently in the budget.
func (b *RetryBudget) Tokens() float64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.tokens
}

type retryAttemptKey struct{}

// WithRetryAttempt marks ctx as belonging to in-call retry attempt n (0 is the
// first attempt). Transports such as failmemory use it to tell a deliberate
// in-call retry apart from a new call.
func WithRetryAttempt(ctx context.Context, n int) context.Context {
	return context.WithValue(ctx, retryAttemptKey{}, n)
}

// RetryAttempt returns the in-call retry attempt ctx belongs to, or 0.
func RetryAttempt(ctx context.Context) int {
	n, _ := ctx.Value(retryAttemptKey{}).(int)
	return n
}
