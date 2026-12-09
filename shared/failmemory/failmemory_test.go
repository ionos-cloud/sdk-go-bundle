package failmemory

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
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
	t      *testing.T
	clock  *clock
	be     *backend
	mem    *Memory
	client *http.Client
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
	resp, err := f.client.Do(req)
	if resp != nil {
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
	}
	return resp, err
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

func (f *fixture) backoffErr(c call) *BackoffError {
	f.t.Helper()
	_, err := f.do(c)
	var be *BackoffError
	require.ErrorAs(f.t, err, &be)
	return be
}

func errBody(code, msg string) string {
	return fmt.Sprintf(`{"httpStatus":422,"messages":[{"errorCode":%q,"message":%q}]}`, code, msg)
}

var createServer = call{method: http.MethodPost, path: serversPath, body: `{"properties":{"name":"a"}}`}

func TestCapacityFailureBlocksSameOperation(t *testing.T) {
	f := newFixture(t, Options{})
	f.be.set(http.MethodPost, serversPath, reply{status: 422, body: errBody("VDC-5-601", "[VDC-5-601] no free resources")})

	assert.True(t, f.sent(createServer))

	be := f.backoffErr(createServer)
	assert.Equal(t, "POST /cloudapi/v6/datacenters/{datacenterId}/servers", be.Operation)
	assert.Equal(t, "dc1", be.VDC)
	assert.Equal(t, "VDC-5-601", be.Code)
	assert.Equal(t, errclass.BackoffThenStop, be.Class)
	assert.Equal(t, 1, be.Failures)
	assert.Equal(t, 422, be.LastStatus)
	assert.Contains(t, be.Error(), "[VDC-5-601] no free resources")

	cl := errclass.Classify(fmt.Errorf("wrapped: %w", be))
	assert.Equal(t, errclass.Classification{Class: errclass.BackoffThenStop, RetryAfter: 30 * time.Second,
		Code: "VDC-5-601", HTTPStatus: 422, Source: errclass.SourceFailureMemory}, cl)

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
	assert.True(t, f.sent(createServer), "window passed")
	assert.Equal(t, 60*time.Second, f.backoffErr(createServer).Until.Sub(f.clock.Now()), "window doubles")
}

func TestWindowCapAndGiveUp(t *testing.T) {
	f := newFixture(t, Options{})
	f.be.set(http.MethodPost, serversPath, reply{status: 422, body: errBody("VDC-5-601", "no capacity")})

	var windows []time.Duration
	for range 8 {
		require.True(t, f.sent(createServer))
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
		require.True(t, f.sent(createServer))
		be := f.backoffErr(createServer)
		require.False(t, be.GaveUp, "gave up after only %s", elapsed)
		w := be.Until.Sub(f.clock.Now())
		require.Equal(t, 15*m, w)
		f.clock.Advance(w)
		elapsed += w
	}

	require.True(t, f.sent(createServer))
	be := f.backoffErr(createServer)
	assert.True(t, be.GaveUp)
	assert.Equal(t, errclass.Terminal, be.Classification().Class)
	assert.Contains(t, be.Error(), "giving up")
}

func TestJitterStaysWithinHalfToFullWindow(t *testing.T) {
	f := newFixture(t, Options{Rand: func() float64 { return 0 }})
	f.be.set(http.MethodPost, serversPath, reply{status: 422, body: errBody("VDC-5-601", "no capacity")})
	require.True(t, f.sent(createServer))
	assert.Equal(t, 15*time.Second, f.backoffErr(createServer).Until.Sub(f.clock.Now()))
}

func TestSuccessClears(t *testing.T) {
	f := newFixture(t, Options{})
	f.be.set(http.MethodPost, serversPath, reply{status: 422, body: errBody("VDC-5-601", "no capacity")})
	require.True(t, f.sent(createServer))
	f.clock.Advance(30 * time.Second)

	f.be.set(http.MethodPost, serversPath, reply{status: 202, body: "{}"})
	require.True(t, f.sent(createServer))
	assert.Equal(t, 0, f.mem.Len())

	f.be.set(http.MethodPost, serversPath, reply{status: 422, body: errBody("VDC-5-601", "no capacity")})
	require.True(t, f.sent(createServer))
	assert.Equal(t, 1, f.backoffErr(createServer).Failures, "count restarted")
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

func TestAsyncFailureBlocksPollAndOriginalCall(t *testing.T) {
	f := newFixture(t, Options{})
	statusPath := "/cloudapi/v6/requests/r1/status"
	f.be.set(http.MethodPost, serversPath, reply{status: 202, body: "{}",
		header: http.Header{"Location": {host + statusPath}}})
	f.be.set(http.MethodGet, statusPath, reply{status: 200,
		body: `{"id":"r1","metadata":{"status":"FAILED","message":"[VDC-5-601] no free resources"}}`})

	poll := call{method: http.MethodGet, path: statusPath}
	require.True(t, f.sent(createServer))
	require.True(t, f.sent(poll))

	be := f.backoffErr(poll)
	assert.Equal(t, "GET "+statusPath, be.Operation)
	assert.Equal(t, "dc1", be.VDC, "VDC taken from the call that created the request")
	assert.Equal(t, "VDC-5-601", be.Code)
	assert.Equal(t, http.StatusOK, be.LastStatus)

	be = f.backoffErr(createServer)
	assert.Equal(t, errclass.BackoffThenStop, be.Class)

	assert.True(t, f.sent(call{method: http.MethodGet, path: "/cloudapi/v6/requests/r2/status"}), "other request")
}

func TestRepeatedAsyncFailuresKeepCounting(t *testing.T) {
	f := newFixture(t, Options{})
	statusPath := func(i int) string { return fmt.Sprintf("/cloudapi/v6/requests/r%d/status", i) }
	failed := reply{status: 200, body: `{"metadata":{"status":"FAILED","message":"[VDC-5-601] no free resources"}}`}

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
	f.be.set(http.MethodGet, statusPath(7), reply{status: 200, body: `{"metadata":{"status":"DONE"}}`})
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
	f.be.set(http.MethodPost, serversPath, reply{status: 422, body: errBody("VDC-5-601", "no capacity")})
	require.True(t, f.sent(createServer))
	f.clock.Advance(time.Minute)

	f.be.set(http.MethodPost, serversPath, reply{status: 202, body: "{}",
		header: http.Header{"Location": {host + statusPath}}})
	f.be.set(http.MethodGet, statusPath, reply{status: 200, body: `{"metadata":{"status":"RUNNING"}}`})
	require.True(t, f.sent(createServer))
	require.True(t, f.sent(call{method: http.MethodGet, path: statusPath}))

	f.be.set(http.MethodGet, statusPath, reply{status: 200, body: `{"metadata":{"status":"FAILED","message":"Unknown error"}}`})
	require.True(t, f.sent(call{method: http.MethodGet, path: statusPath}))
	be := f.backoffErr(createServer)
	assert.Equal(t, errclass.Retry, be.Class, "async failure without a known code is still remembered")
	assert.Equal(t, 5*time.Second, be.Until.Sub(f.clock.Now()))

	f.clock.Advance(5 * time.Second)
	f.be.set(http.MethodGet, statusPath, reply{status: 200, body: `{"metadata":{"status":"DONE"}}`})
	require.True(t, f.sent(call{method: http.MethodGet, path: statusPath}))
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
	f.be.set(http.MethodPost, serversPath, reply{status: 422, body: errBody("VDC-5-601", "no capacity")})
	require.True(t, f.sent(createServer))
	f.clock.Advance(30*time.Second + time.Minute + time.Second)
	require.True(t, f.sent(createServer))
	assert.Equal(t, 1, f.backoffErr(createServer).Failures)
}

func TestMaxEntries(t *testing.T) {
	f := newFixture(t, Options{MaxEntries: 2})
	for i := range 3 {
		path := fmt.Sprintf("/cloudapi/v6/datacenters/dc%d/servers", i)
		f.be.set(http.MethodPost, path, reply{status: 422, body: errBody("VDC-5-601", "no capacity")})
		require.True(t, f.sent(call{method: http.MethodPost, path: path}))
		f.clock.Advance(time.Second)
	}
	assert.Equal(t, 2, f.mem.Len())
	assert.True(t, f.sent(call{method: http.MethodPost, path: "/cloudapi/v6/datacenters/dc0/servers"}), "oldest evicted")
}

func TestPoliciesOverride(t *testing.T) {
	f := newFixture(t, Options{Policies: map[errclass.Class]Policy{errclass.BackoffThenStop: {Base: 2 * time.Minute}}})
	f.be.set(http.MethodPost, serversPath, reply{status: 422, body: errBody("VDC-5-601", "no capacity")})
	require.True(t, f.sent(createServer))
	assert.Equal(t, 2*time.Minute, f.backoffErr(createServer).Until.Sub(f.clock.Now()))
}

func TestResponseBodyStaysReadable(t *testing.T) {
	f := newFixture(t, Options{})
	body := errBody("VDC-5-601", "no capacity")
	f.be.set(http.MethodPost, serversPath, reply{status: 422, body: body})

	req, err := http.NewRequest(http.MethodPost, host+serversPath, strings.NewReader("{}"))
	require.NoError(t, err)
	resp, err := f.client.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	got, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, body, string(got))
}

func TestBlockedRequestReturnsBeforeTransport(t *testing.T) {
	f := newFixture(t, Options{})
	f.be.set(http.MethodPost, serversPath, reply{status: 422, body: errBody("VDC-5-601", "no capacity")})
	require.True(t, f.sent(createServer))

	req, err := http.NewRequest(http.MethodPost, host+serversPath, strings.NewReader(createServer.body))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer token-a")
	err = f.mem.Check(req)
	var be *BackoffError
	require.True(t, errors.As(err, &be))
}
