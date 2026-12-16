package retry

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ionos-cloud/sdk-go-bundle/shared"
	"github.com/ionos-cloud/sdk-go-bundle/shared/errclass"
	"github.com/ionos-cloud/sdk-go-bundle/shared/failmemory"
)

// fakeTime replaces the clock, sleep and jitter for one test. Sleeping
// advances the clock; jitter is off (every wait is the full d).
func fakeTime(t *testing.T) *[]time.Duration {
	t.Helper()
	cur := time.Now()
	oldNow, oldSleep, oldRand := opNow, opSleep, randFloat64
	t.Cleanup(func() { opNow, opSleep, randFloat64 = oldNow, oldSleep, oldRand })
	var waits []time.Duration
	opNow = func() time.Time { return cur }
	opSleep = func(ctx context.Context, d time.Duration) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		waits = append(waits, d)
		cur = cur.Add(d)
		return nil
	}
	randFloat64 = func() float64 { return 1 }
	return &waits
}

// failing returns an op that fails with errs in turn, then succeeds, and a
// pointer to the number of calls.
func failing(errs ...error) (func(context.Context) error, *int) {
	n := 0
	return func(context.Context) error {
		n++
		if n <= len(errs) {
			return errs[n-1]
		}
		return nil
	}, &n
}

// forever returns an op that always fails with err.
func forever(err error) (func(context.Context) error, *int) {
	n := 0
	return func(context.Context) error { n++; return err }, &n
}

// requestFailed is the error the generated WaitForRequest functions return.
func requestFailed(code string) error {
	return errors.New("Request r1 failed: [" + code + "] something")
}

type classifiedErr struct{ cl errclass.Classification }

func (e classifiedErr) Error() string                           { return "classified" }
func (e classifiedErr) Classification() errclass.Classification { return e.cl }

func operationErr(t *testing.T, err error) *OperationError {
	t.Helper()
	var oe *OperationError
	require.ErrorAs(t, err, &oe)
	return oe
}

func TestOperationSucceedsFirstTime(t *testing.T) {
	waits := fakeTime(t)
	op, n := failing()
	require.NoError(t, Operation(context.Background(), op, OperationOptions{}))
	assert.Equal(t, 1, *n)
	assert.Empty(t, *waits)
}

func TestOperationRetriesAsyncCapacityFailure(t *testing.T) {
	waits := fakeTime(t)
	var infos []RetryInfo
	op, n := failing(requestFailed("VDC-5-601"), requestFailed("VDC-5-601"))
	err := Operation(context.Background(), op, OperationOptions{OnRetry: func(i RetryInfo) { infos = append(infos, i) }})
	require.NoError(t, err)
	assert.Equal(t, 3, *n)
	assert.Equal(t, []time.Duration{30 * time.Second, time.Minute}, *waits, "BackoffThenStop policy")
	require.Len(t, infos, 2)
	assert.Equal(t, 1, infos[0].Attempt)
	assert.Equal(t, errclass.BackoffThenStop, infos[0].Classification.Class)
	assert.Equal(t, "VDC-5-601", infos[0].Classification.Code)
	assert.Equal(t, 30*time.Second, infos[0].Wait)
}

func TestOperationStopsAtMaxElapsed(t *testing.T) {
	waits := fakeTime(t)
	cause := requestFailed("VDC-5-601")
	op, n := forever(cause)
	err := Operation(context.Background(), op, OperationOptions{})

	oe := operationErr(t, err)
	assert.Equal(t, StopMaxElapsed, oe.Reason)
	m := time.Minute
	// 30s+1m+2m+4m+8m+15m+15m = 45.5m; one more 15m wait would pass 1h.
	assert.Equal(t, []time.Duration{30 * time.Second, m, 2 * m, 4 * m, 8 * m, 15 * m, 15 * m}, *waits)
	assert.Equal(t, 8, *n)
	assert.Equal(t, 8, oe.Attempts)
	assert.Equal(t, 45*m+30*time.Second, oe.Elapsed)
	assert.ErrorIs(t, err, cause)
	assert.Equal(t, errclass.BackoffThenStop, errclass.Classify(err).Class, "the last error's class is kept")
	assert.Contains(t, err.Error(), "max elapsed time reached")
	assert.Contains(t, err.Error(), "[VDC-5-601]")
}

func TestOperationMaxElapsedOverride(t *testing.T) {
	waits := fakeTime(t)
	op, _ := forever(requestFailed("VDC-5-601"))
	err := Operation(context.Background(), op, OperationOptions{MaxElapsed: 2 * time.Minute})
	assert.Equal(t, StopMaxElapsed, operationErr(t, err).Reason)
	assert.Equal(t, []time.Duration{30 * time.Second, time.Minute}, *waits)
}

func TestOperationRechecksMaxElapsedAfterWaiting(t *testing.T) {
	fakeTime(t)
	sleep := opSleep
	opSleep = func(ctx context.Context, d time.Duration) error {
		return sleep(ctx, d+31*time.Second) // a slow OnRetry, or a timer that wakes late
	}
	op, n := forever(requestFailed("VDC-5-601"))
	err := Operation(context.Background(), op, OperationOptions{MaxElapsed: time.Minute})

	oe := operationErr(t, err)
	assert.Equal(t, StopMaxElapsed, oe.Reason)
	assert.Equal(t, 1, *n, "the planned start (30s) was within MaxElapsed, the actual one (61s) is not")
	assert.Equal(t, 61*time.Second, oe.Elapsed)
}

func TestOperationShortRetryGivesUpAfterTenMinutes(t *testing.T) {
	fakeTime(t)
	op, _ := forever(requestFailed("VDC-5-110"))
	oe := operationErr(t, Operation(context.Background(), op, OperationOptions{}))
	assert.Equal(t, StopGaveUp, oe.Reason)
	assert.GreaterOrEqual(t, oe.Elapsed, 10*time.Minute)
	assert.Less(t, oe.Elapsed, 11*time.Minute)
}

func TestOperationStopsOnTerminal(t *testing.T) {
	waits := fakeTime(t)
	apiErr := shared.NewGenericOpenAPIError("422", []byte(`{"messages":[{"errorCode":"VDC-5-101"}]}`), nil, http.StatusUnprocessableEntity)
	op, n := forever(apiErr)
	err := Operation(context.Background(), op, OperationOptions{})

	oe := operationErr(t, err)
	assert.Equal(t, StopTerminal, oe.Reason)
	assert.Equal(t, 1, *n)
	assert.Empty(t, *waits)
	var got *shared.GenericOpenAPIError
	assert.ErrorAs(t, err, &got, "the API error stays reachable")
}

func TestOperationDoesNotRetryUnknownOutcome(t *testing.T) {
	for _, cause := range []error{
		errors.New("connection reset by peer"),
		requestFailed("VDC-9-999"),
		shared.NewGenericOpenAPIError("503", nil, nil, http.StatusServiceUnavailable),
	} {
		fakeTime(t)
		op, n := forever(cause)
		oe := operationErr(t, Operation(context.Background(), op, OperationOptions{}))
		assert.Equal(t, StopNotRetryable, oe.Reason, cause.Error())
		assert.Equal(t, 1, *n, cause.Error())
	}
}

func TestOperationRetryUnknown(t *testing.T) {
	waits := fakeTime(t)
	op, n := failing(errors.New("connection reset by peer"), errors.New("connection reset by peer"))
	require.NoError(t, Operation(context.Background(), op, OperationOptions{RetryUnknown: true}))
	assert.Equal(t, 3, *n)
	assert.Equal(t, []time.Duration{5 * time.Second, 10 * time.Second}, *waits, "Retry policy")
}

func TestOperationRetriesKnownRetryCode(t *testing.T) {
	waits := fakeTime(t)
	op, _ := failing(requestFailed("VDC-5-1959"))
	require.NoError(t, Operation(context.Background(), op, OperationOptions{}))
	assert.Equal(t, []time.Duration{5 * time.Second}, *waits)
}

func TestOperationWaitsOutFailureMemoryWithoutCounting(t *testing.T) {
	waits := fakeTime(t)
	blocked := classifiedErr{errclass.Classification{Class: errclass.BackoffThenStop, Code: "VDC-5-601",
		Source: errclass.SourceFailureMemory, RetryAfter: 40 * time.Second}}
	op, n := failing(blocked, blocked, requestFailed("VDC-5-601"))
	require.NoError(t, Operation(context.Background(), op, OperationOptions{}))
	assert.Equal(t, 4, *n)
	assert.Equal(t, []time.Duration{40 * time.Second, 40 * time.Second, 30 * time.Second}, *waits,
		"blocked attempts wait out the window and are not counted as failures")
}

func TestOperationStopsWhenFailureMemoryGaveUp(t *testing.T) {
	fakeTime(t)
	gaveUp := &failmemory.BackoffError{Code: "VDC-5-601", Class: errclass.BackoffThenStop, GaveUp: true,
		Until: time.Now().Add(time.Minute)}
	op, n := forever(gaveUp)
	oe := operationErr(t, Operation(context.Background(), op, OperationOptions{}))
	assert.Equal(t, StopTerminal, oe.Reason)
	assert.Equal(t, 1, *n)
}

func TestOperationRetryAfterLongerThanBackoff(t *testing.T) {
	waits := fakeTime(t)
	slow := classifiedErr{errclass.Classification{Class: errclass.BackoffThenStop, Code: "VDC-5-10",
		Source: errclass.SourceCode, RetryAfter: 5 * time.Minute}}
	op, _ := failing(slow)
	require.NoError(t, Operation(context.Background(), op, OperationOptions{}))
	assert.Equal(t, []time.Duration{5 * time.Minute}, *waits)
}

func TestOperationPolicyOverride(t *testing.T) {
	waits := fakeTime(t)
	op, _ := failing(requestFailed("VDC-5-601"), requestFailed("VDC-5-601"))
	opts := OperationOptions{Policies: map[errclass.Class]failmemory.Policy{errclass.BackoffThenStop: {Base: time.Second}}}
	require.NoError(t, Operation(context.Background(), op, opts))
	assert.Equal(t, []time.Duration{time.Second, 2 * time.Second}, *waits)
}

func TestOperationStopsBeforeContextDeadline(t *testing.T) {
	waits := fakeTime(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	op, n := forever(requestFailed("VDC-5-601"))
	oe := operationErr(t, Operation(ctx, op, OperationOptions{}))
	assert.Equal(t, StopContext, oe.Reason)
	assert.Equal(t, 1, *n)
	assert.Empty(t, *waits, "does not sleep into a deadline it cannot make")
}

func TestOperationStopsWhenContextCanceled(t *testing.T) {
	fakeTime(t)
	ctx, cancel := context.WithCancel(context.Background())
	n := 0
	op := func(context.Context) error {
		n++
		if n == 2 {
			cancel()
		}
		return requestFailed("VDC-5-601")
	}
	oe := operationErr(t, Operation(ctx, op, OperationOptions{}))
	assert.Equal(t, StopContext, oe.Reason)
	assert.Equal(t, 2, n)
}
