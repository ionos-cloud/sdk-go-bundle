package failmemory

import (
	"bytes"
	"log"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ionos-cloud/sdk-go-bundle/shared"
	"github.com/ionos-cloud/sdk-go-bundle/shared/errclass"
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

func TestLogsFirstFailureBlocksAndGiveUp(t *testing.T) {
	buf := captureLog(t, shared.Debug)
	var blocked, gaveUp []*BackoffError
	var f *fixture
	f = newFixture(t, Options{
		Policies: map[errclass.Class]Policy{errclass.ShortRetry: {GiveUpAfter: 3 * time.Second}},
		// The hooks take the lock: they must be called without it held.
		OnBlock:  func(be *BackoffError) { _ = f.mem.Len(); blocked = append(blocked, be) },
		OnGiveUp: func(be *BackoffError) { _ = f.mem.Len(); gaveUp = append(gaveUp, be) },
	})
	f.be.set(http.MethodPost, serversPath, reply{status: 409, body: errBody("VDC-5-110", "[VDC-5-110] busy")})

	// Failures at 0s (window 1s), 1s (2s), 3s (gives up: 3s since the first),
	// 7s (already given up).
	for range 4 {
		require.True(t, f.sent(createServer))
		be := f.backoffErr(createServer)
		f.clock.Advance(be.Until.Sub(f.clock.Now()))
	}

	op := "POST /cloudapi/v6/datacenters/{datacenterId}/servers"
	assert.Equal(t, []string{" failmemory: " + op + " failed with 409 VDC-5-110 (ShortRetry), blocking repeats for 1s"},
		linesWith(buf, "blocking repeats"), "first failure only")
	assert.Equal(t, []string{" failmemory: giving up on " + op + ": failing with 409 VDC-5-110 (ShortRetry) since " +
		"2026-11-24T12:00:00Z (3 failures); letting one call through every 4s"},
		linesWith(buf, "giving up"), "give-up logged once")
	assert.Equal(t, " failmemory: blocked "+op+": failed 1 time(s) with 409 VDC-5-110 (ShortRetry), "+
		"next attempt allowed in 1s", linesWith(buf, "blocked")[0])
	assert.Len(t, linesWith(buf, "blocked"), 4)
	assert.NotContains(t, buf.String(), "dc1", "datacenter ID stays out of the log")

	require.Len(t, blocked, 4)
	assert.Equal(t, op, blocked[0].Operation)
	assert.False(t, blocked[0].GaveUp)
	assert.True(t, blocked[3].GaveUp)
	require.Len(t, gaveUp, 1, "OnGiveUp once")
	assert.True(t, gaveUp[0].GaveUp)
	assert.Equal(t, 3, gaveUp[0].Failures)
	assert.Equal(t, "VDC-5-110", gaveUp[0].Code)
	assert.Equal(t, errclass.Terminal, gaveUp[0].Classification().Class)

	// A success clears the memory, so a later give-up is reported again.
	f.be.set(http.MethodPost, serversPath, reply{status: 201, body: "{}"})
	require.True(t, f.sent(createServer))
	f.be.set(http.MethodPost, serversPath, reply{status: 409, body: errBody("VDC-5-110", "[VDC-5-110] busy")})
	for range 3 {
		require.True(t, f.sent(createServer))
		f.clock.Advance(f.backoffErr(createServer).Until.Sub(f.clock.Now()))
	}
	assert.Len(t, gaveUp, 2)
}

func TestLogsAsyncFailure(t *testing.T) {
	buf := captureLog(t, shared.Debug)
	f := newFixture(t, Options{})
	statusPath := "/cloudapi/v6/requests/r1/status"
	f.be.set(http.MethodPost, serversPath, reply{status: 202, body: "{}",
		header: http.Header{"Location": {host + statusPath}}})
	f.be.set(http.MethodGet, statusPath, reply{status: 200,
		body: `{"metadata":{"status":"FAILED","message":"[VDC-5-601] no free resources"}}`})
	require.True(t, f.sent(createServer))
	require.True(t, f.sent(call{method: http.MethodGet, path: statusPath}))

	assert.Equal(t, []string{
		" failmemory: GET " + statusPath + " failed with FAILED VDC-5-601 (BackoffThenStop), blocking repeats for 30s",
		" failmemory: POST /cloudapi/v6/datacenters/{datacenterId}/servers failed with FAILED VDC-5-601 (BackoffThenStop), blocking repeats for 30s",
	}, linesWith(buf, "blocking repeats"))
}

func TestNoLogsWhenOff(t *testing.T) {
	buf := captureLog(t, shared.Off)
	f := newFixture(t, Options{})
	f.be.set(http.MethodPost, serversPath, reply{status: 422, body: errBody("VDC-5-601", "no capacity")})
	require.True(t, f.sent(createServer))
	f.backoffErr(createServer)
	assert.Empty(t, buf.String())
}

func TestOperationOf(t *testing.T) {
	for path, want := range map[string]string{
		"/cloudapi/v6/datacenters/dc1/servers?depth=1&pretty=true": "GET /cloudapi/v6/datacenters/{datacenterId}/servers",
		"/cloudapi/v6/datacenters/dc1/servers/s1/":                 "GET /cloudapi/v6/datacenters/{datacenterId}/servers/s1",
		"/cloudapi/v6/requests/r1/status":                          "GET /cloudapi/v6/requests/r1/status",
	} {
		req, err := http.NewRequest(http.MethodGet, host+path, nil)
		require.NoError(t, err)
		assert.Equal(t, want, OperationOf(req), path)
	}
}
