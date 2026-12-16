package retry

import (
	"bytes"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ionos-cloud/sdk-go-bundle/shared"
)

// captureLog sends the SDK log to the returned buffer at the given level for
// the rest of the test.
func captureLog(t *testing.T, level shared.LogLevel) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	oldLogger, oldLevel := shared.SdkLogger, shared.SdkLogLevel
	t.Cleanup(func() { shared.SdkLogger, shared.SdkLogLevel = oldLogger, oldLevel })
	shared.SdkLogger, shared.SdkLogLevel = log.New(&buf, "", 0), level
	return &buf
}

func linesWith(buf *bytes.Buffer, substr string) []string {
	var out []string
	for _, l := range strings.Split(buf.String(), "\n") {
		if strings.Contains(l, substr) {
			out = append(out, l)
		}
	}
	return out
}

func noJitter(t *testing.T) {
	old := randFloat64
	t.Cleanup(func() { randFloat64 = old })
	randFloat64 = func() float64 { return 1 } // every wait is the full ceiling
}

func serversRequest(t *testing.T, method, body string) *http.Request {
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req, err := http.NewRequest(method,
		"https://api.example.com/cloudapi/v6/datacenters/dc-secret/servers?depth=1&filter.name=secret", r)
	require.NoError(t, err)
	return req
}

const serversOp = "POST /cloudapi/v6/datacenters/{datacenterId}/servers"

func TestRetryLogLine(t *testing.T) {
	buf := captureLog(t, shared.Debug)
	noJitter(t)
	rt := &scripted{steps: []step{{409, errBody("110")}, {409, errBody("110")}, {200, "{}"}}}
	resp, _, err := DoWithApplicationRetry(testConfig(rt, 3), serversRequest(t, http.MethodPost, `{"a":1}`))
	require.NoError(t, err)
	assert.Equal(t, 200, resp.StatusCode)

	assert.Equal(t, []string{
		" retry: " + serversOp + " got 409 VDC-5-110 (ShortRetry), attempt 1/3, waiting 1ms",
		" retry: " + serversOp + " got 409 VDC-5-110 (ShortRetry), attempt 2/3, waiting 2ms",
	}, linesWith(buf, "retry:"))
	assert.NotContains(t, buf.String(), "try no")
	assert.NotContains(t, buf.String(), "Sleeping")
	assert.NotContains(t, linesWith(buf, "retry:")[0], "secret", "no IDs or query parameters")
}

func TestRetryLogsMaxRetries(t *testing.T) {
	buf := captureLog(t, shared.Debug)
	noJitter(t)
	rt := &scripted{steps: []step{{503, ""}}}
	req := serversRequest(t, http.MethodGet, "")
	_, _, err := DoWithApplicationRetry(testConfig(rt, 2), req)
	require.NoError(t, err)
	op := "GET /cloudapi/v6/datacenters/{datacenterId}/servers"
	assert.Equal(t, []string{
		" retry: " + op + " got 503 (Retry), attempt 1/2, waiting 1ms",
		" retry: " + op + " got 503 (Retry), attempt 2/2, giving up: max retries reached",
	}, linesWith(buf, "retry:"))
}

func TestRetryLogsBudgetExhausted(t *testing.T) {
	buf := captureLog(t, shared.Debug)
	rt := &scripted{steps: []step{{409, errBody("110")}}}
	cfg := testConfig(rt, 3)
	cfg.RetryBudget = shared.NewRetryBudget(1, 5, 1)
	_, _, err := DoWithApplicationRetry(cfg, serversRequest(t, http.MethodPost, `{"a":1}`))
	require.NoError(t, err)
	assert.Equal(t, []string{
		" retry: " + serversOp + " got 409 VDC-5-110 (ShortRetry), attempt 1/3, giving up: retry budget exhausted",
	}, linesWith(buf, "retry:"))
}

func TestRetryNoLogsWhenOff(t *testing.T) {
	buf := captureLog(t, shared.Off)
	rt := &scripted{steps: []step{{409, errBody("110")}, {200, "{}"}}}
	_, _, err := DoWithApplicationRetry(testConfig(rt, 3), serversRequest(t, http.MethodPost, `{"a":1}`))
	require.NoError(t, err)
	assert.Empty(t, buf.String())
}

// bodyRecorder records the request bodies that reach it.
type bodyRecorder struct {
	mu     sync.Mutex
	bodies []string
}

func (b *bodyRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
	}
	b.bodies = append(b.bodies, string(body))
	return &http.Response{StatusCode: 200, Status: "200 OK", Header: http.Header{}, Body: http.NoBody}, nil
}

func TestRequestBodyLoggedOnlyAtTraceAndStillSent(t *testing.T) {
	for _, tc := range []struct {
		name      string
		level     shared.LogLevel
		inLog     bool
		authInLog bool
	}{
		{"off", shared.Off, false, false},
		{"debug", shared.Debug, false, false},
		{"trace", shared.Trace, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf := captureLog(t, tc.level)
			rt := &bodyRecorder{}
			req := serversRequest(t, http.MethodPost, `{"password":"hunter2"}`)
			req.Header.Set("Authorization", "Bearer token")
			_, _, err := DoWithApplicationRetry(testConfig(rt, 1), req)
			require.NoError(t, err)
			assert.Equal(t, []string{`{"password":"hunter2"}`}, rt.bodies, "body sent")
			assert.Equal(t, tc.inLog, strings.Contains(buf.String(), "hunter2"), "body in log")
			assert.Equal(t, tc.authInLog, strings.Contains(buf.String(), "Authorization"), "auth in log")
		})
	}
}

func TestOperationLogsRetriesAndStop(t *testing.T) {
	buf := captureLog(t, shared.Debug)
	fakeTime(t)
	op, _ := forever(requestFailed("VDC-5-601"))
	err := Operation(t.Context(), op, OperationOptions{MaxElapsed: 2 * time.Minute})
	require.Error(t, err)
	assert.Equal(t, []string{
		" retry.Operation: attempt 1 failed with VDC-5-601 (BackoffThenStop), waiting 30s",
		" retry.Operation: attempt 2 failed with VDC-5-601 (BackoffThenStop), waiting 1m0s",
		" retry.Operation: stopped after 3 attempt(s) in 1m30s: max elapsed time reached; last error VDC-5-601 (BackoffThenStop)",
	}, linesWith(buf, "retry.Operation"))
}

func TestOperationLogsTerminalStop(t *testing.T) {
	buf := captureLog(t, shared.Debug)
	fakeTime(t)
	op, _ := forever(requestFailed("VDC-5-1030"))
	require.Error(t, Operation(t.Context(), op, OperationOptions{}))
	assert.Len(t, linesWith(buf, "retry.Operation: stopped after 1 attempt(s) in 0s: terminal error"), 1, buf.String())
}
