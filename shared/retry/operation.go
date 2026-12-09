package retry

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/ionos-cloud/sdk-go-bundle/shared"
	"github.com/ionos-cloud/sdk-go-bundle/shared/errclass"
	"github.com/ionos-cloud/sdk-go-bundle/shared/failmemory"
)

// DefaultOperationMaxElapsed is the default OperationOptions.MaxElapsed. From
// production data, about 43% of VDC-5-601 (no free capacity) and 72% of
// VDC-5-1025 (RAM limit) failures clear within an hour.
const DefaultOperationMaxElapsed = time.Hour

// OperationOptions configures Operation. The zero value uses the defaults.
type OperationOptions struct {
	// MaxElapsed is how long after the first attempt a new attempt may still
	// start, waits included. It never cancels an attempt that is running: use
	// the context for a hard deadline. Default DefaultOperationMaxElapsed.
	MaxElapsed time.Duration
	// Policies overrides failmemory.DefaultPolicies per class, so the waits
	// match the ones failmemory enforces between calls. Fields left zero keep
	// the default. A class's GiveUpAfter also stops Operation.
	Policies map[errclass.Class]failmemory.Policy
	// RetryUnknown also retries errors that no known error code classifies
	// (network errors, 5xx after in-call retries, unknown codes). Their
	// outcome is unknown, so only set it for an operation that is safe to
	// repeat, such as one that looks the resource up before creating it.
	RetryUnknown bool
	// Classifier classifies errors. Nil uses errclass.Default().
	Classifier *errclass.Classifier
	// OnRetry, if set, is called before each wait.
	OnRetry func(RetryInfo)
}

// RetryInfo describes a retry that Operation is about to wait for.
type RetryInfo struct {
	// Attempt is the number of the attempt that failed, from 1.
	Attempt int
	// Err is the error the attempt returned.
	Err error
	// Classification is Err's classification.
	Classification errclass.Classification
	// Wait is how long Operation waits before the next attempt.
	Wait time.Duration
}

// StopReason says why Operation stopped retrying.
type StopReason string

const (
	// StopTerminal means the error is Terminal, including a failure memory
	// that has given up on the call.
	StopTerminal StopReason = "terminal error"
	// StopNotRetryable means the error was not classified by a known code
	// and OperationOptions.RetryUnknown is off.
	StopNotRetryable StopReason = "outcome unknown, not retried"
	// StopGaveUp means the error's class policy GiveUpAfter has passed since
	// the first failure.
	StopGaveUp StopReason = "class give-up time reached"
	// StopMaxElapsed means the next attempt would start after MaxElapsed.
	StopMaxElapsed StopReason = "max elapsed time reached"
	// StopContext means the context is done, or its deadline would pass
	// before the next attempt.
	StopContext StopReason = "context done"
)

// OperationError is returned by Operation when the operation did not succeed.
// It wraps the last attempt's error, so errors.As, errors.Is and
// errclass.Classify still see it.
type OperationError struct {
	// Reason says why Operation stopped.
	Reason StopReason
	// Attempts is the number of attempts made.
	Attempts int
	// Elapsed is the time from the first attempt until Operation stopped.
	Elapsed time.Duration
	// Classification is the last error's classification.
	Classification errclass.Classification
	// Err is the last attempt's error.
	Err error
}

// Error implements error.
func (e *OperationError) Error() string {
	return fmt.Sprintf("operation stopped after %d attempt(s) in %s (%s): %v",
		e.Attempts, e.Elapsed.Round(time.Second), e.Reason, e.Err)
}

// Unwrap returns the last attempt's error.
func (e *OperationError) Unwrap() error {
	return e.Err
}

// Test hooks.
var (
	opNow   = time.Now
	opSleep = func(ctx context.Context, d time.Duration) error {
		if d <= 0 {
			return ctx.Err()
		}
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			return nil
		}
	}
)

// Operation runs op until it succeeds, retrying with backoff the failures that
// errclass says may clear by themselves, and returns nil or an
// *OperationError.
//
// It is meant for whole operations whose failure arrives after the call that
// started them, such as creating a resource and waiting for its request:
//
//	err := retry.Operation(ctx, func(ctx context.Context) error {
//		_, apiResp, err := client.ServersApi.DatacentersServersPost(ctx, dcID).Server(s).Execute()
//		if err != nil {
//			return err
//		}
//		_, err = client.WaitForRequest(ctx, apiResp.Header.Get("Location"))
//		return err
//	}, retry.OperationOptions{})
//
// DoWithApplicationRetry cannot retry those: the create call returned 202, and
// the failure only shows on the status poll ("Request <id> failed: [VDC-5-601]
// ..."), where the original request is no longer at hand.
//
// What is retried, by the error's errclass classification:
//   - ShortRetry, BackoffThenStop, and Retry decided by a known error code:
//     these codes mean the request was rejected, not applied, so repeating it
//     is safe;
//   - a *failmemory.BackoffError: nothing was sent, Operation waits for the
//     time left in its window;
//   - other Retry errors only with OperationOptions.RetryUnknown.
//
// It stops on Terminal errors (including a failure memory that gave up), when
// the class policy's GiveUpAfter has passed since the first failure, when the
// next attempt would start after MaxElapsed, or when the context is done or its
// deadline would pass during the wait.
//
// The wait after the n-th failure is d/2 + rand*d/2 with d = min(Max,
// Base*2^(n-1)) from the class policy, the same schedule failmemory enforces
// between calls, or the error's RetryAfter when that is longer. Waits for a
// failure memory window do not count as failures.
func Operation(ctx context.Context, op func(context.Context) error, opts OperationOptions) error {
	classifier := opts.Classifier
	if classifier == nil {
		classifier = errclass.Default()
	}
	maxElapsed := opts.MaxElapsed
	if maxElapsed <= 0 {
		maxElapsed = DefaultOperationMaxElapsed
	}
	policies := failmemory.DefaultPolicies()
	for class, p := range opts.Policies {
		d := policies[class]
		if p.Base > 0 {
			d.Base = p.Base
		}
		if p.Max > 0 {
			d.Max = p.Max
		}
		if p.GiveUpAfter > 0 {
			d.GiveUpAfter = p.GiveUpAfter
		}
		policies[class] = d
	}

	start := opNow()
	var (
		failures     int
		firstFailure time.Time
	)
	for attempt := 1; ; attempt++ {
		err := op(ctx)
		if err == nil {
			return nil
		}
		now := opNow()
		cl := classifier.Classify(err)
		stop := func(reason StopReason) error {
			oe := &OperationError{Reason: reason, Attempts: attempt, Elapsed: opNow().Sub(start),
				Classification: cl, Err: err}
			shared.LogDebug(" retry.Operation: stopped after %d attempt(s) in %s: %s; last error %s\n",
				oe.Attempts, roundWait(oe.Elapsed), oe.Reason, describeClass(cl))
			return oe
		}

		if ctx.Err() != nil {
			return stop(StopContext)
		}
		if cl.Class == errclass.Terminal {
			return stop(StopTerminal)
		}
		blocked := cl.Source == errclass.SourceFailureMemory
		if !blocked && cl.Source != errclass.SourceCode && !opts.RetryUnknown {
			return stop(StopNotRetryable)
		}

		var wait time.Duration
		if blocked && cl.RetryAfter > 0 {
			wait = cl.RetryAfter
		} else {
			failures++
			if failures == 1 {
				firstFailure = now
			}
			p := policies[cl.Class]
			if p.GiveUpAfter > 0 && now.Sub(firstFailure) >= p.GiveUpAfter {
				return stop(StopGaveUp)
			}
			wait = max(backoffWindow(p, failures), cl.RetryAfter)
		}

		if now.Add(wait).Sub(start) > maxElapsed {
			return stop(StopMaxElapsed)
		}
		if deadline, ok := ctx.Deadline(); ok && now.Add(wait).After(deadline) {
			return stop(StopContext)
		}

		if opts.OnRetry != nil {
			opts.OnRetry(RetryInfo{Attempt: attempt, Err: err, Classification: cl, Wait: wait})
		}
		shared.LogDebug(" retry.Operation: attempt %d failed with %s, waiting %s\n",
			attempt, describeClass(cl), roundWait(wait))
		if opSleep(ctx, wait) != nil {
			return stop(StopContext)
		}
	}
}

// describeClass formats cl for the log, e.g. "VDC-5-601 (BackoffThenStop)",
// "409 (Retry)", or "failure memory block VDC-5-601 (BackoffThenStop)".
func describeClass(cl errclass.Classification) string {
	var s string
	switch {
	case cl.Code != "":
		s = cl.Code
	case cl.HTTPStatus != 0:
		s = strconv.Itoa(cl.HTTPStatus)
	default:
		s = string(cl.Source)
	}
	if cl.Source == errclass.SourceFailureMemory {
		s = "failure memory block " + s
	}
	return s + " (" + cl.Class.String() + ")"
}

// backoffWindow returns the jittered wait after the n-th failure under p.
func backoffWindow(p failmemory.Policy, n int) time.Duration {
	d := p.Base
	for i := 1; i < n && d < p.Max; i++ {
		d *= 2
	}
	d = min(d, p.Max)
	if d <= 0 {
		return 0
	}
	return d/2 + time.Duration(randFloat64()*float64(d/2))
}
