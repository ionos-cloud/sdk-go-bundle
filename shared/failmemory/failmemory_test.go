package failmemory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ionos-cloud/sdk-go-bundle/shared"
	"github.com/ionos-cloud/sdk-go-bundle/shared/errclass"
)

const (
	host        = "https://api.ionos.com"
	serversPath = "/cloudapi/v6/datacenters/dc1/servers"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type reply struct {
	status int
	body   string
	header http.Header
}

// backend answers every request with the reply for "METHOD path", and counts
// the requests that reached it.
type backend struct {
	mu      sync.Mutex
	replies map[string]reply
	calls   int
}

func (b *backend) set(method, path string, r reply) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.replies[method+" "+path] = r
}

func (b *backend) RoundTrip(req *http.Request) (*http.Response, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls++
	r, ok := b.replies[req.Method+" "+req.URL.Path]
	if !ok {
		r = reply{status: http.StatusOK, body: "{}"}
	}
	h := r.header
	if h == nil {
		h = http.Header{}
	}
	return &http.Response{
		StatusCode: r.status,
		Status:     fmt.Sprintf("%d %s", r.status, http.StatusText(r.status)),
		Header:     h,
		Body:       io.NopCloser(strings.NewReader(r.body)),
		Request:    req,
	}, nil
}

func (b *backend) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls
}

type fixture struct {
	t        *testing.T
	clock    *clock
	be       *backend
	mem      *Memory
	client   *http.Client
	requests int
}

func newFixture(t *testing.T, opts Options) *fixture {
	c := &clock{t: time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)}
	opts.Now = c.Now
	if opts.Rand == nil {
		opts.Rand = func() float64 { return 1 } // window = the full un-jittered d
	}
	be := &backend{replies: map[string]reply{}}
	mem := New(opts)
	return &fixture{t: t, clock: c, be: be, mem: mem, client: &http.Client{Transport: mem.RoundTripper(be)}}
}

type call struct {
	method, path, body, token, contract string
	ctx                                 context.Context
}

func (f *fixture) do(c call) (*http.Response, error) {
	f.t.Helper()
	resp, err := f.client.Do(f.request(c))
	if resp != nil {
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
	}
	return resp, err
}

func (f *fixture) request(c call) *http.Request {
	f.t.Helper()
	if c.token == "" {
		c.token = "token-a"
	}
	if c.ctx == nil {
		c.ctx = context.Background()
	}
	var body io.Reader
	if c.body != "" {
		body = strings.NewReader(c.body)
	}
	req, err := http.NewRequestWithContext(c.ctx, c.method, host+c.path, body)
	require.NoError(f.t, err)
	req.Header.Set("Authorization", "Bearer "+c.token)
	if c.contract != "" {
		req.Header.Set(ContractHeader, c.contract)
	}
	return req
}

// sent reports whether the call reached the backend.
func (f *fixture) sent(c call) bool {
	f.t.Helper()
	before := f.be.count()
	_, err := f.do(c)
	reached := f.be.count() > before
	if !reached {
		var be *BackoffError
		require.ErrorAs(f.t, err, &be)
	}
	return reached
}

// check is Memory.Check for a call whose outcome is not observed.
func (f *fixture) check(req *http.Request) error {
	_, err := f.mem.check(req)
	return err
}

func (f *fixture) backoffErr(c call) *BackoffError {
	f.t.Helper()
	_, err := f.do(c)
	var be *BackoffError
	require.ErrorAs(f.t, err, &be)
	return be
}

// failAsync sends c, which the API accepts with the given status (201 or 202)
// and a Location pointing at a new request, then polls that request, which
// has FAILED with msg. This is how capacity and limit errors such as VDC-5-601
// arrive: never as an HTTP error status.
func (f *fixture) failAsync(c call, accepted int, msg string) {
	f.t.Helper()
	f.async(c, accepted, statusBody("FAILED", msg))
}

// doneAsync sends c, which the API accepts with the given status, then polls
// its request, which is DONE.
func (f *fixture) doneAsync(c call, accepted int) {
	f.t.Helper()
	f.async(c, accepted, statusBody("DONE", ""))
}

func (f *fixture) async(c call, accepted int, statusBody string) {
	f.t.Helper()
	f.requests++
	statusPath := fmt.Sprintf("/cloudapi/v6/requests/async-%d/status", f.requests)
	f.be.set(c.method, c.path, reply{status: accepted, body: "{}",
		header: http.Header{"Location": {host + statusPath}}})
	f.be.set(http.MethodGet, statusPath, reply{status: http.StatusOK, body: statusBody})
	require.True(f.t, f.sent(c), "call blocked")
	require.True(f.t, f.sent(call{method: http.MethodGet, path: statusPath, token: c.token, contract: c.contract}),
		"poll blocked")
}

// capacityCode is the code capacity errors fail with; noCapacity is the message
// a request that fails with it reports.
const (
	capacityCode = "VDC-5-601"
	noCapacity   = "[" + capacityCode + "] no free resources"
)

// statusBody is the body of GET /requests/{id}/status for a request in the
// given status, with msg as its message if it is not empty.
func statusBody(status, msg string) string {
	var st requestStatus
	st.Metadata.Status, st.Metadata.Message = status, msg
	b, err := json.Marshal(st)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func errBody(code, msg string) string {
	return fmt.Sprintf(`{"httpStatus":422,"messages":[{"errorCode":%q,"message":%q}]}`, code, msg)
}

var createServer = call{method: http.MethodPost, path: serversPath, body: `{"properties":{"name":"a"}}`}

func TestCapacityFailureBlocksSameOperation(t *testing.T) {
	// The create is accepted (201 or 202); the capacity error only shows when
	// its request is polled.
	for _, accepted := range []int{http.StatusCreated, http.StatusAccepted} {
		t.Run(strconv.Itoa(accepted), func(t *testing.T) { testCapacityFailureBlocksSameOperation(t, accepted) })
	}
}

func testCapacityFailureBlocksSameOperation(t *testing.T, accepted int) {
	f := newFixture(t, Options{})
	f.failAsync(createServer, accepted, noCapacity)

	be := f.backoffErr(createServer)
	assert.Equal(t, "POST /cloudapi/v6/datacenters/{datacenterId}/servers", be.Operation)
	assert.Equal(t, "dc1", be.VDC)
	assert.Equal(t, capacityCode, be.Code)
	assert.Equal(t, errclass.BackoffThenStop, be.Class)
	assert.Equal(t, 1, be.Failures)
	assert.Equal(t, http.StatusOK, be.LastStatus, "the status of the poll that reported FAILED")
	assert.Contains(t, be.Error(), noCapacity)

	cl := errclass.Classify(fmt.Errorf("wrapped: %w", be))
	assert.Equal(t, errclass.Classification{Class: errclass.BackoffThenStop, RetryAfter: 30 * time.Second,
		Code: capacityCode, HTTPStatus: http.StatusOK, Source: errclass.SourceFailureMemory}, cl)

	other := createServer
	other.body = `{"properties":{"name":"b"}}`
	assert.False(t, f.sent(other), "capacity is about the target, not the body")

	other = createServer
	other.path = "/cloudapi/v6/datacenters/dc2/servers"
	assert.True(t, f.sent(other), "other VDC")

	other = createServer
	other.token = "token-b"
	assert.True(t, f.sent(other), "other credentials")

	other = createServer
	other.contract = "123"
	assert.True(t, f.sent(other), "other contract")

	assert.True(t, f.sent(call{method: http.MethodGet, path: serversPath}), "other operation")

	f.clock.Advance(30 * time.Second)
	f.failAsync(createServer, accepted, noCapacity) // window passed: sent again, fails again
	assert.Equal(t, 60*time.Second, f.backoffErr(createServer).Until.Sub(f.clock.Now()), "window doubles")
}

func TestWindowCapAndGiveUp(t *testing.T) {
	f := newFixture(t, Options{})

	var windows []time.Duration
	for range 8 {
		f.failAsync(createServer, http.StatusAccepted, noCapacity)
		be := f.backoffErr(createServer)
		w := be.Until.Sub(f.clock.Now())
		windows = append(windows, w)
		f.clock.Advance(w)
	}
	m := time.Minute
	assert.Equal(t, []time.Duration{30 * time.Second, m, 2 * m, 4 * m, 8 * m, 15 * m, 15 * m, 15 * m}, windows)

	// Keeps retrying every 15 minutes, without giving up, for a whole day.
	elapsed := 30*time.Second + m + 2*m + 4*m + 8*m + 3*15*m
	for elapsed < 24*time.Hour {
		f.failAsync(createServer, http.StatusAccepted, noCapacity)
		be := f.backoffErr(createServer)
		require.False(t, be.GaveUp, "gave up after only %s", elapsed)
		w := be.Until.Sub(f.clock.Now())
		require.Equal(t, 15*m, w)
		f.clock.Advance(w)
		elapsed += w
	}

	f.failAsync(createServer, http.StatusAccepted, noCapacity)
	be := f.backoffErr(createServer)
	assert.True(t, be.GaveUp)
	assert.Equal(t, errclass.Terminal, be.Classification().Class)
	assert.Contains(t, be.Error(), "giving up")
}

func TestJitterStaysWithinHalfToFullWindow(t *testing.T) {
	f := newFixture(t, Options{Rand: func() float64 { return 0 }})
	f.failAsync(createServer, http.StatusAccepted, noCapacity)
	assert.Equal(t, 15*time.Second, f.backoffErr(createServer).Until.Sub(f.clock.Now()))
}

func TestSuccessClears(t *testing.T) {
	f := newFixture(t, Options{})
	f.failAsync(createServer, http.StatusAccepted, noCapacity)
	f.clock.Advance(30 * time.Second)
	f.failAsync(createServer, http.StatusAccepted, noCapacity)
	require.Equal(t, 2, f.backoffErr(createServer).Failures)
	f.clock.Advance(time.Minute)

	// An accepted call whose request reaches DONE clears the count.
	f.doneAsync(createServer, http.StatusAccepted)
	assert.True(t, f.sent(createServer), "not blocked after DONE")
	f.failAsync(createServer, http.StatusAccepted, noCapacity)
	assert.Equal(t, 1, f.backoffErr(createServer).Failures, "count restarted after DONE")
	f.clock.Advance(30 * time.Second)

	// So does a call that succeeds without an asynchronous request.
	f.be.set(http.MethodPost, serversPath, reply{status: http.StatusCreated, body: "{}"})
	require.True(t, f.sent(createServer))
	f.failAsync(createServer, http.StatusAccepted, noCapacity)
	assert.Equal(t, 1, f.backoffErr(createServer).Failures, "count restarted after a synchronous success")
}

func TestTerminalFailureIsScopedToTheBody(t *testing.T) {
	f := newFixture(t, Options{})
	f.be.set(http.MethodPost, serversPath, reply{status: 422, body: errBody("VDC-5-101", "bad parameter")})
	require.True(t, f.sent(createServer))

	be := f.backoffErr(createServer)
	assert.Equal(t, errclass.Terminal, be.Class)
	assert.Equal(t, time.Minute, be.Until.Sub(f.clock.Now()))

	other := createServer
	other.body = `{"properties":{"name":"fixed"}}`
	assert.True(t, f.sent(other), "a different request is not blocked by a rejected one")
}

// TestSuccessKeepsOtherRequestsTerminalFailures checks that a successful
// request clears what it disproves (failures of the target, and its own
// rejection) but not the rejection of a different request, nor the lease of a
// probe of that rejection.
func TestSuccessKeepsOtherRequestsTerminalFailures(t *testing.T) {
	rejected := reply{status: 422, body: errBody("VDC-5-101", "bad parameter")}
	fixed := createServer
	fixed.body = `{"properties":{"name":"fixed"}}`
	succeed := map[string]func(f *fixture, c call){
		"synchronous": func(f *fixture, c call) {
			f.be.set(c.method, c.path, reply{status: http.StatusCreated, body: "{}"})
			require.True(t, f.sent(c))
		},
		"asynchronous DONE": func(f *fixture, c call) { f.doneAsync(c, http.StatusAccepted) },
	}
	for name, succeed := range succeed {
		t.Run(name, func(t *testing.T) {
			t.Run("other body, inside the window", func(t *testing.T) {
				f := newFixture(t, Options{})
				f.be.set(http.MethodPost, serversPath, rejected)
				require.True(t, f.sent(createServer))

				succeed(f, fixed)
				be := f.backoffErr(createServer)
				assert.Equal(t, 1, be.Failures, "the rejection is kept, with its count")
			})
			t.Run("other body, while the rejection's probe is in flight", func(t *testing.T) {
				f := newFixture(t, Options{})
				f.be.set(http.MethodPost, serversPath, rejected)
				require.True(t, f.sent(createServer))
				f.clock.Advance(f.backoffErr(createServer).Until.Sub(f.clock.Now()))
				p, err := f.mem.check(f.request(createServer))
				require.NoError(t, err)
				require.NotZero(t, p)

				succeed(f, fixed)
				var be *BackoffError
				assert.ErrorAs(t, f.check(f.request(createServer)), &be, "the probe is still in flight")
			})
			t.Run("same body", func(t *testing.T) {
				f := newFixture(t, Options{})
				f.be.set(http.MethodPost, serversPath, rejected)
				require.True(t, f.sent(createServer))
				f.clock.Advance(f.backoffErr(createServer).Until.Sub(f.clock.Now()))

				succeed(f, createServer)
				assert.Equal(t, 0, f.mem.Len())
			})
			t.Run("other body clears failures of the target", func(t *testing.T) {
				f := newFixture(t, Options{})
				f.be.set(http.MethodPost, serversPath, rejected)
				require.True(t, f.sent(createServer))
				f.failAsync(fixed, http.StatusAccepted, noCapacity)
				require.Equal(t, 2, f.mem.Len())
				f.clock.Advance(f.backoffErr(fixed).Until.Sub(f.clock.Now()))

				succeed(f, fixed)
				assert.Equal(t, 1, f.mem.Len(), "only the rejection of the other body is left")
				assert.Equal(t, "VDC-5-101", f.backoffErr(createServer).Code)
			})
		})
	}
}

func TestCheckHashesBodyOnlyWhenNeeded(t *testing.T) {
	f := newFixture(t, Options{})
	hashed := 0
	newReq := func() *http.Request {
		req, err := http.NewRequest(http.MethodPost, host+serversPath, strings.NewReader(createServer.body))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer token-a")
		getBody := req.GetBody
		req.GetBody = func() (io.ReadCloser, error) { hashed++; return getBody() }
		return req
	}

	require.NoError(t, f.check(newReq()))
	assert.Zero(t, hashed, "nothing remembered: body not read")

	f.failAsync(createServer, http.StatusAccepted, noCapacity)
	f.clock.Advance(f.backoffErr(createServer).Until.Sub(f.clock.Now()))
	f.be.set(http.MethodPost, serversPath, reply{status: http.StatusCreated, body: "{}"})
	hashed = 0
	resp, err := f.client.Do(newReq())
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Zero(t, hashed, "a success with no body-scoped entry open: body not read")
	require.Equal(t, 0, f.mem.Len())

	f.be.set(http.MethodPost, serversPath, reply{status: 422, body: errBody("VDC-5-101", "bad parameter")})
	require.True(t, f.sent(createServer))
	var be *BackoffError
	require.ErrorAs(t, f.check(newReq()), &be)
	assert.Equal(t, 1, hashed, "a body-scoped entry is open: body read once")
}

func TestShortRetryWindowIsShortAndGivesUp(t *testing.T) {
	f := newFixture(t, Options{})
	f.be.set(http.MethodPost, serversPath, reply{status: 409, body: errBody("", "[VDC-5-110] concurrent transaction")})
	require.True(t, f.sent(createServer))
	be := f.backoffErr(createServer)
	assert.Equal(t, "VDC-5-110", be.Code)
	assert.Equal(t, errclass.ShortRetry, be.Class)
	assert.Equal(t, time.Second, be.Until.Sub(f.clock.Now()))

	var elapsed time.Duration
	for elapsed < 10*time.Minute {
		require.False(t, f.backoffErr(createServer).GaveUp, "gave up after only %s", elapsed)
		f.clock.Advance(10 * time.Second)
		elapsed += 10 * time.Second
		require.True(t, f.sent(createServer))
	}
	assert.True(t, f.backoffErr(createServer).GaveUp)
}

func TestNotRemembered(t *testing.T) {
	f := newFixture(t, Options{})
	for _, r := range []reply{
		{status: 404, body: errBody("309", "[VDC-5-601] not found")},
		{status: 500, body: "oops"},
		{status: 503, body: ""},
		{status: 429, body: ""},
		{status: 422, body: errBody("99999", "[VDC-9-99999] unknown code")},
		{status: 409, body: errBody("", "conflict")},
	} {
		f.be.set(http.MethodPost, serversPath, r)
		assert.True(t, f.sent(createServer), r.status)
		assert.True(t, f.sent(createServer), r.status)
	}
	assert.Equal(t, 0, f.mem.Len())
}

func TestRetryAfterExtendsWindow(t *testing.T) {
	f := newFixture(t, Options{})
	f.be.set(http.MethodPost, serversPath, reply{status: 503, body: errBody("VDC-5-10", "maintenance"),
		header: http.Header{"Retry-After": {"600"}}})
	require.True(t, f.sent(createServer))
	assert.Equal(t, 10*time.Minute, f.backoffErr(createServer).Until.Sub(f.clock.Now()))

	f.mem.Reset()
	f.be.set(http.MethodPost, serversPath, reply{status: 503, body: errBody("VDC-5-10", "maintenance"),
		header: http.Header{"Retry-After": {"7200"}}})
	require.True(t, f.sent(createServer))
	assert.Equal(t, DefaultMaxWindow, f.backoffErr(createServer).Until.Sub(f.clock.Now()), "capped")
}

func TestAsyncFailureBlocksOriginalCallNotPoll(t *testing.T) {
	f := newFixture(t, Options{})
	statusPath := "/cloudapi/v6/requests/r1/status"
	f.be.set(http.MethodPost, serversPath, reply{status: 202, body: "{}",
		header: http.Header{"Location": {host + statusPath}}})
	f.be.set(http.MethodGet, statusPath, reply{status: 200,
		body: statusBody("FAILED", noCapacity)})

	poll := call{method: http.MethodGet, path: statusPath}
	require.True(t, f.sent(createServer))
	require.True(t, f.sent(poll))

	be := f.backoffErr(createServer)
	assert.Equal(t, errclass.BackoffThenStop, be.Class)
	assert.Equal(t, "dc1", be.VDC)
	assert.Equal(t, capacityCode, be.Code)
	assert.Equal(t, http.StatusOK, be.LastStatus)

	assert.True(t, f.sent(poll), "re-polling a failed request is not blocked")
}

func TestRepollingFailedRequestCountsOnce(t *testing.T) {
	f := newFixture(t, Options{})
	statusPath := "/cloudapi/v6/requests/r1/status"
	f.be.set(http.MethodPost, serversPath, reply{status: 202, body: "{}",
		header: http.Header{"Location": {host + statusPath}}})
	f.be.set(http.MethodGet, statusPath, reply{status: 200,
		body: statusBody("FAILED", noCapacity)})
	poll := call{method: http.MethodGet, path: statusPath}
	require.True(t, f.sent(createServer))
	require.True(t, f.sent(poll))
	until := f.backoffErr(createServer).Until

	// Polling again, inside or after the window, is not a new failure.
	require.True(t, f.sent(poll))
	f.clock.Advance(until.Sub(f.clock.Now()))
	require.True(t, f.sent(poll))
	require.True(t, f.sent(poll))

	f.be.set(http.MethodPost, serversPath, reply{status: 202, body: "{}",
		header: http.Header{"Location": {host + "/cloudapi/v6/requests/r2/status"}}})
	require.True(t, f.sent(createServer), "window of the single failure has passed")
}

func TestFailedRequestThatEndsDoneClears(t *testing.T) {
	f := newFixture(t, Options{})
	statusPath := "/cloudapi/v6/requests/r1/status"
	f.be.set(http.MethodPost, serversPath, reply{status: 202, body: "{}",
		header: http.Header{"Location": {host + statusPath}}})
	f.be.set(http.MethodGet, statusPath, reply{status: 200,
		body: statusBody("FAILED", noCapacity)})
	poll := call{method: http.MethodGet, path: statusPath}
	require.True(t, f.sent(createServer))
	require.True(t, f.sent(poll))
	f.backoffErr(createServer)

	f.be.set(http.MethodGet, statusPath, reply{status: 200, body: statusBody("DONE", "")})
	require.True(t, f.sent(poll))
	assert.Equal(t, 0, f.mem.Len())
	assert.True(t, f.sent(createServer), "not blocked once the request is DONE")
}

func TestExpiredLinkIsIgnored(t *testing.T) {
	f := newFixture(t, Options{RequestTTL: time.Hour})
	oldPath := "/cloudapi/v6/requests/old/status"
	f.be.set(http.MethodPost, serversPath, reply{status: 202, body: "{}",
		header: http.Header{"Location": {host + oldPath}}})
	require.True(t, f.sent(createServer))
	f.clock.Advance(time.Hour + time.Second)

	// A current failure is not cleared by the old request's DONE.
	f.failAsync(createServer, http.StatusAccepted, noCapacity)
	f.be.set(http.MethodGet, oldPath, reply{status: 200, body: statusBody("DONE", "")})
	require.True(t, f.sent(call{method: http.MethodGet, path: oldPath}))
	assert.Equal(t, 1, f.backoffErr(createServer).Failures)

	// Nor is the old request's FAILED counted.
	f.be.set(http.MethodPost, serversPath, reply{status: 202, body: "{}",
		header: http.Header{"Location": {host + "/cloudapi/v6/requests/old2/status"}}})
	f.clock.Advance(f.backoffErr(createServer).Until.Sub(f.clock.Now()))
	require.True(t, f.sent(createServer))
	f.clock.Advance(time.Hour + time.Second)
	f.be.set(http.MethodGet, "/cloudapi/v6/requests/old2/status", reply{status: 200,
		body: statusBody("FAILED", noCapacity)})
	require.True(t, f.sent(call{method: http.MethodGet, path: "/cloudapi/v6/requests/old2/status"}))
	assert.True(t, f.sent(createServer))
}

func TestPollErrorIsNotRemembered(t *testing.T) {
	f := newFixture(t, Options{})
	statusPath := "/cloudapi/v6/requests/r1/status"
	f.be.set(http.MethodPost, serversPath, reply{status: 202, body: "{}",
		header: http.Header{"Location": {host + statusPath}}})
	require.True(t, f.sent(createServer))

	f.be.set(http.MethodGet, statusPath, reply{status: 503, body: errBody("VDC-5-10", "maintenance")})
	poll := call{method: http.MethodGet, path: statusPath}
	require.True(t, f.sent(poll))
	assert.True(t, f.sent(poll), "a poll is never blocked")
	assert.Equal(t, 0, f.mem.Len())

	// The request is still linked: its FAILED is counted for the original call.
	f.be.set(http.MethodGet, statusPath, reply{status: 200, body: statusBody("FAILED", noCapacity)})
	require.True(t, f.sent(poll))
	assert.Equal(t, 1, f.backoffErr(createServer).Failures)
}

func TestUnlinkedAsyncFailureIsNotRemembered(t *testing.T) {
	f := newFixture(t, Options{})
	statusPath := "/cloudapi/v6/requests/unknown/status"
	f.be.set(http.MethodGet, statusPath, reply{status: 200,
		body: statusBody("FAILED", noCapacity)})
	poll := call{method: http.MethodGet, path: statusPath}
	require.True(t, f.sent(poll))
	require.True(t, f.sent(poll))
	assert.True(t, f.sent(createServer))
}

func TestRepeatedAsyncFailuresKeepCounting(t *testing.T) {
	f := newFixture(t, Options{})
	statusPath := func(i int) string { return fmt.Sprintf("/cloudapi/v6/requests/r%d/status", i) }
	failed := reply{status: 200, body: statusBody("FAILED", noCapacity)}

	// Each re-send is accepted with 202 and fails on the poll, as capacity
	// errors usually do. The 202 must not reset the count.
	m := time.Minute
	var windows []time.Duration
	for i := range 7 {
		f.be.set(http.MethodPost, serversPath, reply{status: 202, body: "{}",
			header: http.Header{"Location": {host + statusPath(i)}}})
		f.be.set(http.MethodGet, statusPath(i), failed)
		require.True(t, f.sent(createServer), "cycle %d", i)
		require.True(t, f.sent(call{method: http.MethodGet, path: statusPath(i)}), "cycle %d", i)

		be := f.backoffErr(createServer)
		assert.Equal(t, i+1, be.Failures, "cycle %d", i)
		w := be.Until.Sub(f.clock.Now())
		windows = append(windows, w)
		f.clock.Advance(w)
	}
	assert.Equal(t, []time.Duration{30 * time.Second, m, 2 * m, 4 * m, 8 * m, 15 * m, 15 * m}, windows)

	// DONE on the next request clears the original call and restarts the count.
	f.be.set(http.MethodPost, serversPath, reply{status: 202, body: "{}",
		header: http.Header{"Location": {host + statusPath(7)}}})
	f.be.set(http.MethodGet, statusPath(7), reply{status: 200, body: statusBody("DONE", "")})
	require.True(t, f.sent(createServer))
	require.True(t, f.sent(call{method: http.MethodGet, path: statusPath(7)}))
	assert.True(t, f.sent(createServer), "not blocked after DONE")

	f.be.set(http.MethodPost, serversPath, reply{status: 202, body: "{}",
		header: http.Header{"Location": {host + statusPath(8)}}})
	f.be.set(http.MethodGet, statusPath(8), failed)
	require.True(t, f.sent(createServer))
	require.True(t, f.sent(call{method: http.MethodGet, path: statusPath(8)}))
	assert.Equal(t, 1, f.backoffErr(createServer).Failures, "count restarted after DONE")
}

func TestAsyncDoneClears(t *testing.T) {
	f := newFixture(t, Options{})
	statusPath := "/cloudapi/v6/requests/r1/status"
	f.be.set(http.MethodPost, serversPath, reply{status: 202, body: "{}",
		header: http.Header{"Location": {host + statusPath}}})
	f.be.set(http.MethodGet, statusPath, reply{status: 200, body: statusBody("RUNNING", "")})
	require.True(t, f.sent(createServer))
	require.True(t, f.sent(call{method: http.MethodGet, path: statusPath}))

	f.be.set(http.MethodGet, statusPath, reply{status: 200, body: statusBody("FAILED", "Unknown error")})
	require.True(t, f.sent(call{method: http.MethodGet, path: statusPath}))
	be := f.backoffErr(createServer)
	assert.Equal(t, errclass.Retry, be.Class, "async failure without a known code is still remembered")
	assert.Equal(t, 5*time.Second, be.Until.Sub(f.clock.Now()))

	// The re-sent call is accepted as a new request, which reaches DONE.
	f.clock.Advance(5 * time.Second)
	f.doneAsync(createServer, http.StatusAccepted)
	assert.Equal(t, 0, f.mem.Len())
	assert.True(t, f.sent(createServer))
}

func TestInCallRetryAttemptsAreNotBlocked(t *testing.T) {
	f := newFixture(t, Options{})
	f.be.set(http.MethodPost, serversPath, reply{status: 409, body: errBody("VDC-5-110", "concurrent")})
	require.True(t, f.sent(createServer))

	retry := createServer
	retry.ctx = shared.WithRetryAttempt(context.Background(), 1)
	assert.True(t, f.sent(retry))
	assert.Equal(t, 2, f.backoffErr(createServer).Failures, "retries are still recorded")
}

func TestForgetAfterRestartsCount(t *testing.T) {
	f := newFixture(t, Options{ForgetAfter: time.Minute})
	f.failAsync(createServer, http.StatusAccepted, noCapacity)
	f.clock.Advance(30*time.Second + time.Minute + time.Second)
	f.failAsync(createServer, http.StatusAccepted, noCapacity)
	assert.Equal(t, 1, f.backoffErr(createServer).Failures)
}

func TestMaxEntries(t *testing.T) {
	f := newFixture(t, Options{MaxEntries: 2})
	for i := range 3 {
		path := fmt.Sprintf("/cloudapi/v6/datacenters/dc%d/servers", i)
		f.be.set(http.MethodPost, path, reply{status: 422, body: errBody("VDC-5-101", "bad parameter")})
		require.True(t, f.sent(call{method: http.MethodPost, path: path}))
		f.clock.Advance(time.Second)
	}
	assert.Equal(t, 2, f.mem.Len())
	assert.True(t, f.sent(call{method: http.MethodPost, path: "/cloudapi/v6/datacenters/dc0/servers"}), "oldest evicted")
}

func TestPoliciesOverride(t *testing.T) {
	f := newFixture(t, Options{Policies: map[errclass.Class]Policy{errclass.BackoffThenStop: {Base: 2 * time.Minute}}})
	f.failAsync(createServer, http.StatusAccepted, noCapacity)
	assert.Equal(t, 2*time.Minute, f.backoffErr(createServer).Until.Sub(f.clock.Now()))
}

func TestResponseBodyStaysReadable(t *testing.T) {
	statusPath := "/cloudapi/v6/requests/r1/status"
	for name, tc := range map[string]struct {
		method, path string
		reply        reply
		linked       bool
	}{
		"error response": {http.MethodPost, serversPath,
			reply{status: 422, body: errBody("VDC-5-101", "bad parameter")}, false},
		"FAILED request status": {http.MethodGet, statusPath,
			reply{status: 200, body: statusBody("FAILED", noCapacity)}, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, Options{})
			if tc.linked {
				f.be.set(http.MethodPost, serversPath, reply{status: 202, body: "{}",
					header: http.Header{"Location": {host + statusPath}}})
				require.True(t, f.sent(createServer))
			}
			f.be.set(tc.method, tc.path, tc.reply)
			req, err := http.NewRequest(tc.method, host+tc.path, nil)
			require.NoError(t, err)
			resp, err := f.client.Do(req)
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()
			got, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			assert.Equal(t, tc.reply.body, string(got))
			assert.Equal(t, 1, f.mem.Len(), "and the failure was recorded")
		})
	}
}

func TestBlockedRequestReturnsBeforeTransport(t *testing.T) {
	f := newFixture(t, Options{})
	f.failAsync(createServer, http.StatusAccepted, noCapacity)

	req, err := http.NewRequest(http.MethodPost, host+serversPath, strings.NewReader(createServer.body))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer token-a")
	err = f.check(req)
	var be *BackoffError
	require.True(t, errors.As(err, &be))
}

func TestOneProbePerWindow(t *testing.T) {
	response := func(status int, body string, h http.Header) *http.Response {
		if h == nil {
			h = http.Header{}
		}
		return &http.Response{StatusCode: status, Status: http.StatusText(status), Header: h,
			Body: io.NopCloser(strings.NewReader(body))}
	}
	accepted := http.Header{"Location": {host + "/cloudapi/v6/requests/probe/status"}}
	for name, tc := range map[string]struct {
		outcome     func(f *fixture, probe *http.Request, p probeID)
		nextAllowed bool
	}{
		"in flight":     {func(*fixture, *http.Request, probeID) {}, false},
		"lease ran out": {func(f *fixture, _ *http.Request, _ probeID) { f.clock.Advance(30 * time.Second) }, true},
		"transport error": {func(f *fixture, probe *http.Request, p probeID) {
			f.mem.observe(probe, p, nil, errors.New("connection reset"))
		}, true},
		"failure without a known code": {func(f *fixture, probe *http.Request, p probeID) {
			f.mem.observe(probe, p, response(500, "{}", nil), nil)
		}, true},
		"not found": {func(f *fixture, probe *http.Request, p probeID) {
			f.mem.observe(probe, p, response(404, "{}", nil), nil)
		}, true},
		"success": {func(f *fixture, probe *http.Request, p probeID) {
			f.mem.observe(probe, p, response(201, "{}", nil), nil)
		}, true},
		"accepted, request still running": {func(f *fixture, probe *http.Request, p probeID) {
			f.mem.observe(probe, p, response(202, "{}", accepted), nil)
		}, false},
		"accepted, request FAILED": {func(f *fixture, probe *http.Request, p probeID) {
			f.mem.observe(probe, p, response(202, "{}", accepted), nil)
			f.be.set(http.MethodGet, "/cloudapi/v6/requests/probe/status", reply{status: 200, body: statusBody("FAILED", "")})
			require.True(t, f.sent(call{method: http.MethodGet, path: "/cloudapi/v6/requests/probe/status"}))
		}, false},
		"accepted, request DONE": {func(f *fixture, probe *http.Request, p probeID) {
			f.mem.observe(probe, p, response(202, "{}", accepted), nil)
			f.be.set(http.MethodGet, "/cloudapi/v6/requests/probe/status", reply{status: 200, body: statusBody("DONE", "")})
			require.True(t, f.sent(call{method: http.MethodGet, path: "/cloudapi/v6/requests/probe/status"}))
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, Options{})
			f.failAsync(createServer, http.StatusAccepted, noCapacity)
			f.clock.Advance(f.backoffErr(createServer).Until.Sub(f.clock.Now()))

			probe := f.request(createServer)
			p, err := f.mem.check(probe)
			require.NoError(t, err, "the first call after the window is the probe")
			require.NotZero(t, p)
			var be *BackoffError
			require.ErrorAs(t, f.check(f.request(createServer)), &be, "others wait for the probe")
			assert.Equal(t, 30*time.Second, be.Until.Sub(f.clock.Now()), "for one window at most")

			tc.outcome(f, probe, p)
			next := f.check(f.request(createServer))
			if tc.nextAllowed {
				assert.NoError(t, next)
			} else {
				assert.ErrorAs(t, next, &be)
			}
		})
	}
}

// TestOnlyTheProbeEndsItsLease checks that a recovery probe's lease is ended
// only by the probe itself, not by the outcome of another call of the same
// operation: a call that does not hold the lease (a different body, which the
// probed entry does not match, possibly the probe of its own entry, or an
// in-call retry attempt, which skips Check) must not let a second call through
// while the probe is in flight.
func TestOnlyTheProbeEndsItsLease(t *testing.T) {
	response := func(status int, body string) *http.Response {
		return &http.Response{StatusCode: status, Status: http.StatusText(status), Header: http.Header{},
			Body: io.NopCloser(strings.NewReader(body))}
	}
	otherBody := createServer
	otherBody.body = `{"properties":{"name":"other"}}`
	retryAttempt := createServer
	retryAttempt.ctx = shared.WithRetryAttempt(context.Background(), 1)

	rejected := reply{status: 422, body: errBody("VDC-5-101", "bad parameter")}
	terminal := func(f *fixture) {
		f.be.set(http.MethodPost, serversPath, rejected)
		require.True(t, f.sent(createServer))
	}
	terminalBoth := func(f *fixture) {
		terminal(f)
		require.True(t, f.sent(otherBody))
	}
	capacity := func(f *fixture) { f.failAsync(createServer, http.StatusAccepted, noCapacity) }
	notFound := func(f *fixture, other *http.Request, p probeID) { f.mem.observe(other, p, response(404, "{}"), nil) }
	reset := func(f *fixture, other *http.Request, p probeID) {
		f.mem.observe(other, p, nil, errors.New("connection reset"))
	}

	for name, tc := range map[string]struct {
		fail       func(f *fixture)
		other      call
		otherProbe bool // whether the other call is the probe of an entry of its own
		outcome    func(f *fixture, other *http.Request, p probeID)
	}{
		"terminal, other body not found":       {terminal, otherBody, false, notFound},
		"terminal, other body transport error": {terminal, otherBody, false, reset},
		"terminal, other body failure without a known code": {terminal, otherBody, false,
			func(f *fixture, other *http.Request, p probeID) { f.mem.observe(other, p, response(500, "{}"), nil) }},
		"terminal, other body rejected": {terminal, otherBody, false,
			func(f *fixture, other *http.Request, p probeID) {
				f.mem.observe(other, p, response(rejected.status, rejected.body), nil)
			}},
		"terminal, other body probing its own failure, not found": {terminalBoth, otherBody, true, notFound},
		"capacity, in-call retry attempt transport error":         {capacity, retryAttempt, false, reset},
		"capacity, in-call retry attempt not found":               {capacity, retryAttempt, false, notFound},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, Options{})
			tc.fail(f)
			f.clock.Advance(f.backoffErr(createServer).Until.Sub(f.clock.Now()))

			p, err := f.mem.check(f.request(createServer))
			require.NoError(t, err, "the first call after the window is the probe")
			require.NotZero(t, p)
			var be *BackoffError
			require.ErrorAs(t, f.check(f.request(createServer)), &be, "others wait for the probe")

			other := f.request(tc.other)
			otherP, err := f.mem.check(other)
			require.NoError(t, err, "the other call is let through: it does not match the probed entry, or skips Check")
			require.Equal(t, tc.otherProbe, otherP != 0)
			require.NotEqual(t, p, otherP)
			tc.outcome(f, other, otherP)

			assert.ErrorAs(t, f.check(f.request(createServer)), &be,
				"the probe is still in flight, so the next call must still wait for it")
		})
	}
}

func TestProbeFailureStartsNextWindow(t *testing.T) {
	f := newFixture(t, Options{})
	f.failAsync(createServer, http.StatusAccepted, noCapacity)
	f.clock.Advance(f.backoffErr(createServer).Until.Sub(f.clock.Now()))

	f.failAsync(createServer, http.StatusAccepted, noCapacity) // the probe, which fails
	be := f.backoffErr(createServer)
	assert.Equal(t, 2, be.Failures)
	assert.Equal(t, time.Minute, be.Until.Sub(f.clock.Now()), "the next window, not the probe's lease")
	f.clock.Advance(time.Minute)
	assert.True(t, f.sent(createServer), "next probe")
}

func TestTerminalFailureIsAboutTheQuery(t *testing.T) {
	f := newFixture(t, Options{})
	f.be.set(http.MethodGet, serversPath, reply{status: 422, body: errBody("VDC-5-101", "bad parameter")})
	bad := call{method: http.MethodGet, path: serversPath + "?depth=20&pretty=true"}
	require.True(t, f.sent(bad))

	be := f.backoffErr(call{method: http.MethodGet, path: serversPath + "?pretty=true&depth=20"})
	assert.Equal(t, "GET /cloudapi/v6/datacenters/{datacenterId}/servers", be.Operation, "the operation has no query")
	assert.Equal(t, errclass.Terminal, be.Class, "the same query in another order is the same request")

	assert.True(t, f.sent(call{method: http.MethodGet, path: serversPath + "?depth=1&pretty=true"}), "corrected query")
	assert.True(t, f.sent(call{method: http.MethodGet, path: serversPath}), "no query")
}

func TestTerminalFailureIsAboutTheWholeBody(t *testing.T) {
	f := newFixture(t, Options{})
	f.be.set(http.MethodPost, serversPath, reply{status: 422, body: errBody("VDC-5-101", "bad parameter")})
	prefix := `{"properties":{"userData":"` + strings.Repeat("a", 2<<20) + `",`
	bad := call{method: http.MethodPost, path: serversPath, body: prefix + `"cores":0}}`}
	require.True(t, f.sent(bad))
	assert.Equal(t, errclass.Terminal, f.backoffErr(bad).Class)
	assert.True(t, f.sent(call{method: http.MethodPost, path: serversPath, body: prefix + `"cores":2}}`}),
		"differs only after the first MiB")
}

func TestTerminalFailureWithoutBodyBlocksOnlyThat(t *testing.T) {
	f := newFixture(t, Options{})
	f.be.set(http.MethodPost, serversPath, reply{status: 422, body: errBody("VDC-5-101", "missing body")})
	empty := call{method: http.MethodPost, path: serversPath}
	require.True(t, f.sent(empty))
	assert.Equal(t, errclass.Terminal, f.backoffErr(empty).Class)
	assert.True(t, f.sent(createServer), "a POST with a body is another request")
}

func TestTerminalFailureOfUnreadableBodyIsNotRemembered(t *testing.T) {
	f := newFixture(t, Options{})
	f.be.set(http.MethodPost, serversPath, reply{status: 422, body: errBody("VDC-5-101", "bad parameter")})
	req, err := http.NewRequest(http.MethodPost, host+serversPath, io.NopCloser(strings.NewReader(`{"bad":1}`)))
	require.NoError(t, err)
	require.Nil(t, req.GetBody, "the body cannot be read again")
	resp, err := f.client.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()

	assert.Equal(t, 0, f.mem.Len())
	assert.True(t, f.sent(createServer))
}
