package retry

import (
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
)

type step struct {
	status int
	body   string
}

// scripted returns the steps in order (repeating the last one) and records the
// retry attempt marked on each request's context.
type scripted struct {
	mu       sync.Mutex
	steps    []step
	attempts []int
}

func (s *scripted) RoundTrip(req *http.Request) (*http.Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if req.Body != nil {
		_, _ = io.ReadAll(req.Body)
	}
	i := min(len(s.attempts), len(s.steps)-1)
	s.attempts = append(s.attempts, shared.RetryAttempt(req.Context()))
	st := s.steps[i]
	return &http.Response{
		StatusCode: st.status,
		Status:     fmt.Sprintf("%d %s", st.status, http.StatusText(st.status)),
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader(st.body)),
	}, nil
}

func testConfig(rt http.RoundTripper, maxRetries int) *shared.Configuration {
	cfg := shared.NewConfiguration("", "", "token", "https://api.example.com")
	cfg.HTTPClient = &http.Client{Transport: rt}
	cfg.MaxRetries = maxRetries
	cfg.WaitTime = time.Millisecond
	cfg.MaxWaitTime = 4 * time.Millisecond
	return cfg
}

func newRequest(t *testing.T, method, body string) *http.Request {
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, "https://api.example.com/cloudapi/v6/datacenters", r)
	require.NoError(t, err)
	return req
}

func readBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return string(b)
}

func errBody(code string) string {
	return fmt.Sprintf(`{"httpStatus":409,"messages":[{"errorCode":%q,"message":"[VDC-5-%s] x"}]}`, code, code)
}

func TestDoWithApplicationRetry(t *testing.T) {
	tests := []struct {
		name         string
		method       string
		steps        []step
		maxRetries   int
		wantAttempts []int
		wantStatus   int
		wantBody     string
	}{
		{
			name:         "GET 503 is retried until success",
			method:       http.MethodGet,
			steps:        []step{{503, ""}, {502, ""}, {200, "ok"}},
			maxRetries:   3,
			wantAttempts: []int{0, 1, 2},
			wantStatus:   200,
			wantBody:     "ok",
		},
		{
			name:         "POST 503 is not retried",
			method:       http.MethodPost,
			steps:        []step{{503, "down"}},
			maxRetries:   3,
			wantAttempts: []int{0},
			wantStatus:   503,
			wantBody:     "down",
		},
		{
			name:         "POST rejected with a ShortRetry code is retried",
			method:       http.MethodPost,
			steps:        []step{{409, errBody("110")}, {409, errBody("110")}, {202, "accepted"}},
			maxRetries:   3,
			wantAttempts: []int{0, 1, 2},
			wantStatus:   202,
			wantBody:     "accepted",
		},
		{
			name:         "ShortRetry exhausted returns the full last body",
			method:       http.MethodPost,
			steps:        []step{{409, errBody("110")}},
			maxRetries:   2,
			wantAttempts: []int{0, 1},
			wantStatus:   409,
			wantBody:     errBody("110"),
		},
		{
			name:         "Terminal code is not retried",
			method:       http.MethodPost,
			steps:        []step{{422, errBody("101")}},
			maxRetries:   3,
			wantAttempts: []int{0},
			wantStatus:   422,
			wantBody:     errBody("101"),
		},
		{
			name:         "BackoffThenStop code is left to the caller",
			method:       http.MethodPost,
			steps:        []step{{422, errBody("601")}},
			maxRetries:   3,
			wantAttempts: []int{0},
			wantStatus:   422,
			wantBody:     errBody("601"),
		},
		{
			name:         "POST with a Retry code is left to the caller",
			method:       http.MethodPost,
			steps:        []step{{422, errBody("1959")}},
			maxRetries:   3,
			wantAttempts: []int{0},
			wantStatus:   422,
			wantBody:     errBody("1959"),
		},
		{
			name:         "MaxRetries 0 still sends once",
			method:       http.MethodGet,
			steps:        []step{{503, ""}},
			maxRetries:   0,
			wantAttempts: []int{0},
			wantStatus:   503,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rt := &scripted{steps: tt.steps}
			body := ""
			if tt.method == http.MethodPost {
				body = `{"a":1}`
			}
			resp, _, err := DoWithApplicationRetry(testConfig(rt, tt.maxRetries), newRequest(t, tt.method, body))
			require.NoError(t, err)
			assert.Equal(t, tt.wantStatus, resp.StatusCode)
			assert.Equal(t, tt.wantBody, readBody(t, resp))
			assert.Equal(t, tt.wantAttempts, rt.attempts)
		})
	}
}

func TestRetryBudget(t *testing.T) {
	rt := &scripted{steps: []step{{503, ""}}}
	cfg := testConfig(rt, 10)
	cfg.RetryBudget = shared.NewRetryBudget(10, 5, 1)

	resp, _, err := DoWithApplicationRetry(cfg, newRequest(t, http.MethodGet, ""))
	require.NoError(t, err)
	assert.Equal(t, 503, resp.StatusCode)
	assert.Len(t, rt.attempts, 3, "first attempt plus two retries the budget paid for")

	rt = &scripted{steps: []step{{503, ""}}}
	cfg.HTTPClient = &http.Client{Transport: rt}
	_, _, err = DoWithApplicationRetry(cfg, newRequest(t, http.MethodGet, ""))
	require.NoError(t, err)
	assert.Len(t, rt.attempts, 1, "budget empty")

	rt = &scripted{steps: []step{{200, ""}}}
	cfg.HTTPClient = &http.Client{Transport: rt}
	for range 5 {
		_, _, err = DoWithApplicationRetry(cfg, newRequest(t, http.MethodGet, ""))
		require.NoError(t, err)
	}
	assert.InDelta(t, 5.0, cfg.RetryBudget.Tokens(), 0.001, "successes refill")

	rt = &scripted{steps: []step{{503, ""}}}
	cfg.HTTPClient = &http.Client{Transport: rt}
	cfg.RetryBudget = nil
	_, _, err = DoWithApplicationRetry(cfg, newRequest(t, http.MethodGet, ""))
	require.NoError(t, err)
	assert.Len(t, rt.attempts, 10, "nil budget allows every retry")
}

func TestDefaultConfigurationHasRetryBudget(t *testing.T) {
	assert.NotNil(t, shared.NewConfiguration("", "", "", "").RetryBudget)
	assert.NotNil(t, shared.NewConfigurationFromOptions(shared.ClientOptions{}).RetryBudget)
}

func TestFullJitter(t *testing.T) {
	defer func(f func() float64) { randFloat64 = f }(randFloat64)

	randFloat64 = func() float64 { return 1 }
	ms := time.Millisecond
	var got []time.Duration
	for attempt := range 7 {
		got = append(got, FullJitter(100*ms, 2000*ms, attempt))
	}
	assert.Equal(t, []time.Duration{100 * ms, 200 * ms, 400 * ms, 800 * ms, 1600 * ms, 2000 * ms, 2000 * ms}, got)
	assert.Equal(t, 2000*ms, FullJitter(100*ms, 2000*ms, 1000), "no overflow")

	randFloat64 = func() float64 { return 0.25 }
	assert.Equal(t, 100*ms, FullJitter(100*ms, 2000*ms, 2))

	randFloat64 = func() float64 { return 0 }
	assert.Equal(t, time.Duration(0), FullJitter(100*ms, 2000*ms, 3))

	randFloat64 = func() float64 { return 1 }
	assert.Equal(t, time.Duration(0), FullJitter(0, 2000*ms, 3))
	assert.Equal(t, time.Duration(0), FullJitter(100*ms, 0, 3))
}
