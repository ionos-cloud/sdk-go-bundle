package shared

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRetryBudget(t *testing.T) {
	b := NewRetryBudget(10, 4, 1)
	assert.True(t, b.TryAcquire())
	assert.True(t, b.TryAcquire())
	assert.False(t, b.TryAcquire(), "2 tokens left, retry costs 4")
	b.OnSuccess()
	b.OnSuccess()
	assert.True(t, b.TryAcquire())
	for range 100 {
		b.OnSuccess()
	}
	assert.InDelta(t, 10.0, b.Tokens(), 0.001, "capped at capacity")
}

func TestRetryBudgetDefaultsAndNil(t *testing.T) {
	b := NewRetryBudget(0, -1, 0)
	assert.InDelta(t, float64(DefaultRetryBudgetCapacity), b.Tokens(), 0.001)
	for range DefaultRetryBudgetCapacity / DefaultRetryBudgetRetryCost {
		assert.True(t, b.TryAcquire())
	}
	assert.False(t, b.TryAcquire())

	var nilBudget *RetryBudget
	assert.True(t, nilBudget.TryAcquire())
	nilBudget.OnSuccess()
	assert.Zero(t, nilBudget.Tokens())
}

func TestRetryBudgetConcurrent(t *testing.T) {
	b := NewRetryBudget(100, 1, 1)
	var wg sync.WaitGroup
	var mu sync.Mutex
	granted := 0
	for range 200 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if b.TryAcquire() {
				mu.Lock()
				granted++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	assert.Equal(t, 100, granted)
}

func TestRetryAttempt(t *testing.T) {
	assert.Equal(t, 0, RetryAttempt(context.Background()))
	assert.Equal(t, 3, RetryAttempt(WithRetryAttempt(context.Background(), 3)))
}
