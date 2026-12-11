// IONOS Shared Libraries – Application-level retry

package retry

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httputil"
	"strconv"
	"time"

	"github.com/ionos-cloud/sdk-go-bundle/shared"
	"github.com/ionos-cloud/sdk-go-bundle/shared/errclass"
	"github.com/ionos-cloud/sdk-go-bundle/shared/failmemory"
)

// DoWithApplicationRetry executes an HTTP request with application-level retry
// logic. This is the shared equivalent of the per-product callAPI method.
//
// Retry behaviour:
//   - 502/503/504: retries with backoff (skips POST, whose outcome is unknown)
//   - 429: retries honoring Retry-After header, falls back to backoff
//   - 4xx whose error code errclass classifies as ShortRetry (races, concurrent
//     transactions): retries with backoff, POST included, because the request
//     was rejected and not applied
//   - Other status codes or transport errors: returns immediately
//   - Respects context cancellation during backoff
//
// Backoff is exponential with full jitter: before retry n (starting at 0) it
// sleeps a random duration in [0, min(MaxWaitTime, WaitTime*2^n)). A
// Retry-After header replaces the computed backoff and is capped at MaxWaitTime.
// Configuration.MaxRetries is the total number of attempts.
//
// Every retry also takes from Configuration.RetryBudget, which is shared by all
// calls using the configuration and refilled by successful calls. When it is
// empty the last response is returned without retrying, so a failing backend
// does not get MaxRetries times the traffic. A nil budget allows every retry.
//
// Each attempt's context is marked with shared.WithRetryAttempt, so transports
// such as failmemory can tell retries apart from new calls.
//
// At the SDK's Debug log level it logs one line per retry, and one when it
// stops retrying because of MaxRetries or the retry budget, e.g.
//
//	retry: POST /cloudapi/v6/datacenters/{datacenterId}/servers got 409 VDC-5-110 (ShortRetry), attempt 1/3, waiting 1.2s
//
// The path is logged as failmemory.OperationOf gives it: without the query
// string, and with the datacenter ID replaced. Request and response bodies are
// only logged at Trace.
//
// # Interaction with RoundTripper
//
// client.Do invokes the configured http.RoundTripper, which may be a
// RoundTripper. When a multi-server Strategy is active,
// transport-level network errors and status codes listed in
// FailoverOnStatusCodes are handled by the round tripper before this
// function sees the response: it either receives a successful response or
// err != nil after all failover attempts are exhausted.
//
// Status codes NOT in FailoverOnStatusCodes (including the 502/503/504/429
// that this function retries on) pass through normally.
//
// Worst-case total attempts: Configuration.MaxRetries × Options.MaxRetries.
func DoWithApplicationRetry(
	cfg *shared.Configuration,
	request *http.Request,
) (*http.Response, time.Duration, error) {
	if cfg == nil {
		return nil, 0, errors.New("nil configuration")
	}

	maxAttempts := max(cfg.MaxRetries, 1)
	for attempt := 0; ; attempt++ {
		resp, httpRequestTime, err := doRetryAttempt(cfg, request, attempt)
		if err != nil {
			return resp, httpRequestTime, err
		}
		logResponse(resp)

		backoffTime, retryErr := retryBackoff(resp, request.Method, cfg, attempt)
		if retryErr != nil {
			return resp, httpRequestTime, retryErr
		}
		if backoffTime < 0 {
			if resp.StatusCode < http.StatusBadRequest {
				cfg.RetryBudget.OnSuccess()
			}
			return resp, httpRequestTime, nil
		}

		if attempt >= maxAttempts-1 {
			logRetry(request, resp, "attempt %d/%d, giving up: max retries reached", attempt+1, maxAttempts)
			return resp, httpRequestTime, nil
		}
		if !cfg.RetryBudget.TryAcquire() {
			logRetry(request, resp, "attempt %d/%d, giving up: retry budget exhausted", attempt+1, maxAttempts)
			return resp, httpRequestTime, nil
		}

		wait := min(backoffTime, max(cfg.MaxWaitTime, 0))
		logRetry(request, resp, "attempt %d/%d, waiting %s", attempt+1, maxAttempts, roundWait(wait))

		// Drain body before retrying so the connection can be reused.
		drainBody(resp)

		sleep(request.Context(), wait)
	}
}

// logRetry logs, at Debug level, a retry decision about resp, e.g.
// "retry: POST /cloudapi/v6/datacenters/{datacenterId}/servers got 409
// VDC-5-110 (ShortRetry), attempt 1/3, waiting 1.2s".
func logRetry(request *http.Request, resp *http.Response, format string, args ...any) {
	if !shared.SdkLogLevel.Satisfies(shared.Debug) {
		return
	}
	got := strconv.Itoa(resp.StatusCode)
	cl := classifyResponse(resp)
	if cl.Code != "" {
		got += " " + cl.Code
	}
	got += " (" + cl.Class.String() + ")"
	shared.SdkLogger.Printf(" retry: %s got %s, "+format+"\n",
		append([]any{failmemory.OperationOf(request), got}, args...)...)
}

// roundWait rounds d for the log.
func roundWait(d time.Duration) time.Duration {
	if d >= time.Second {
		return d.Round(100 * time.Millisecond)
	}
	return d.Round(time.Millisecond)
}

func CloneRequestForRetry(req *http.Request) (*http.Request, error) {
	clone := req.Clone(req.Context())
	if req.Body != nil {
		if req.GetBody == nil {
			return nil, errors.New("request body is not replayable (GetBody is nil)")
		}
		b, err := req.GetBody()
		if err != nil {
			return nil, err
		}
		clone.Body = b
	}
	return clone, nil
}

// doRetryAttempt clones the request, executes it, and returns the response.
func doRetryAttempt(cfg *shared.Configuration, request *http.Request, attempt int) (*http.Response, time.Duration, error) {
	clonedRequest, cloneErr := CloneRequestForRetry(
		request.WithContext(shared.WithRetryAttempt(request.Context(), attempt)))
	if cloneErr != nil {
		return nil, 0, cloneErr
	}

	logRequest(clonedRequest)

	httpRequestStartTime := time.Now()
	clonedRequest.Close = true
	resp, err := cfg.HTTPClient.Do(clonedRequest)
	httpRequestTime := time.Since(httpRequestStartTime)

	return resp, httpRequestTime, err
}

// retryBackoff determines the backoff duration based on the response. It
// returns a negative duration if the request should not be retried, or a
// non-nil error if parsing the Retry-After header fails on 429 responses.
func retryBackoff(resp *http.Response, method string, cfg *shared.Configuration, attempt int) (time.Duration, error) {
	switch resp.StatusCode {
	case http.StatusServiceUnavailable,
		http.StatusGatewayTimeout,
		http.StatusBadGateway:
		if method == http.MethodPost {
			return -1, nil
		}
		if d, ok := errclass.RetryAfterHeader(shared.NewAPIResponse(resp)); ok {
			return d, nil
		}
		return FullJitter(cfg.WaitTime, cfg.MaxWaitTime, attempt), nil

	case http.StatusTooManyRequests:
		return parseTooManyRequestsBackoff(resp, FullJitter(cfg.WaitTime, cfg.MaxWaitTime, attempt))

	default:
		if resp.StatusCode >= http.StatusBadRequest && resp.StatusCode < http.StatusInternalServerError &&
			isShortRetry(resp) {
			return FullJitter(cfg.WaitTime, cfg.MaxWaitTime, attempt), nil
		}
		return -1, nil
	}
}

// randFloat64 is replaced in tests.
var randFloat64 = rand.Float64

// FullJitter returns a random duration in [0, min(maxWait, base*2^attempt)),
// the "full jitter" exponential backoff. It returns 0 when base or maxWait is
// not positive.
func FullJitter(base, maxWait time.Duration, attempt int) time.Duration {
	if base <= 0 || maxWait <= 0 {
		return 0
	}
	ceiling := base
	for i := 0; i < attempt && ceiling < maxWait; i++ {
		ceiling *= 2
	}
	ceiling = min(ceiling, maxWait)
	return time.Duration(randFloat64() * float64(ceiling))
}

// maxPeekBytes bounds how much of an error body is read to find its code.
const maxPeekBytes = 64 << 10

// isShortRetry reports whether the error body of resp carries a code that
// errclass classifies as ShortRetry. The body is restored for the caller.
func isShortRetry(resp *http.Response) bool {
	cl := classifyResponse(resp)
	return cl.Source == errclass.SourceCode && cl.Class == errclass.ShortRetry
}

// classifyResponse classifies an error response by its error code, or else
// its status. The body is restored for the caller.
func classifyResponse(resp *http.Response) errclass.Classification {
	var body []byte
	if resp.Body != nil {
		var err error
		body, err = io.ReadAll(io.LimitReader(resp.Body, maxPeekBytes))
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(body), resp.Body), resp.Body}
		if err != nil {
			body = nil
		}
	}
	apiErr := shared.NewGenericOpenAPIError(resp.Status, body, nil, resp.StatusCode)
	return errclass.ClassifyResponse(apiErr, shared.NewAPIResponse(resp))
}

// parseTooManyRequestsBackoff reads the Retry-After header to determine
// the backoff duration, falling back to fallback if the header is absent.
func parseTooManyRequestsBackoff(resp *http.Response, fallback time.Duration) (time.Duration, error) {
	retryAfterSeconds := resp.Header.Get("Retry-After")
	if retryAfterSeconds == "" {
		return fallback, nil
	}

	retryWait, parseErr := time.ParseDuration(retryAfterSeconds + "s")
	if parseErr != nil {
		return -1, parseErr
	}

	return retryWait, nil
}

// drainBody discards and closes the response body so the underlying
// connection can be returned to the pool.
func drainBody(resp *http.Response) {
	if resp != nil && resp.Body != nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
}

// logRequest dumps the outgoing request at Debug level. The body and the
// Authorization header are only included at Trace level.
func logRequest(request *http.Request) {
	if !shared.SdkLogLevel.Satisfies(shared.Debug) {
		return
	}
	trace := shared.SdkLogLevel.Satisfies(shared.Trace)
	logReq := request.Clone(request.Context())
	if !trace {
		logReq.Header.Del("Authorization")
	}
	// The clone shares request's body, which the dump would consume: give it
	// its own copy, so the request is still sent with its body.
	if trace && request.Body != nil && request.Body != http.NoBody {
		if request.GetBody == nil {
			trace = false
		} else if b, err := request.GetBody(); err == nil {
			logReq.Body = b
		} else {
			trace = false
		}
	}
	dump, err := httputil.DumpRequestOut(logReq, trace)
	if err == nil {
		shared.SdkLogger.Printf(" DumpRequestOut : %s\n", string(dump))
	} else {
		shared.SdkLogger.Printf(" DumpRequestOut err: %+v", err)
	}
}

// logResponse dumps the server response at Debug level.
// The response body is only included at Trace level to avoid leaking
// sensitive data.
func logResponse(resp *http.Response) {
	if !shared.SdkLogLevel.Satisfies(shared.Debug) {
		return
	}
	dumpBody := shared.SdkLogLevel.Satisfies(shared.Trace)
	dump, err := httputil.DumpResponse(resp, dumpBody)
	if err == nil {
		shared.SdkLogger.Printf("\n DumpResponse : %s\n", string(dump))
	} else {
		shared.SdkLogger.Printf(" DumpResponse err %+v", err)
	}
}

// BackOff sleeps for the given duration and respects context cancellation.
func BackOff(ctx context.Context, t time.Duration) {
	shared.LogDebug(" Sleeping %s before retrying request\n", t.String())
	sleep(ctx, t)
}

// sleep sleeps for t or until ctx is done.
func sleep(ctx context.Context, t time.Duration) {
	if t <= 0 {
		return
	}
	timer := time.NewTimer(t)
	defer timer.Stop()

	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}
