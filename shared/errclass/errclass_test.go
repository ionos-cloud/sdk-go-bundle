package errclass

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ionos-cloud/sdk-go-bundle/shared"
)

const outOfResourcesMsg = "[VDC-5-601] No free resources available in the requested location"

func apiErr(status int, body string) *shared.GenericOpenAPIError {
	return shared.NewGenericOpenAPIError(fmt.Sprintf("%d %s", status, http.StatusText(status)), []byte(body), nil, status)
}

func apiResp(status int, header http.Header) *shared.APIResponse {
	if header == nil {
		header = http.Header{}
	}
	return &shared.APIResponse{Response: &http.Response{StatusCode: status, Header: header}}
}

func body(code, message string) string {
	return fmt.Sprintf(`{"httpStatus":0,"messages":[{"errorCode":%q,"message":%q}]}`, code, message)
}

type classifiedErr struct{ cl Classification }

func (e classifiedErr) Error() string                  { return "classified" }
func (e classifiedErr) Classification() Classification { return e.cl }

func TestClassifyResponse(t *testing.T) {
	capacity := Classification{Class: BackoffThenStop, Code: "VDC-5-601", Source: SourceCode, Description: "no free capacity"}
	withStatus := func(cl Classification, status int) Classification { cl.HTTPStatus = status; return cl }

	tests := []struct {
		name string
		err  error
		resp *shared.APIResponse
		want Classification
	}{
		{name: "nil error", want: Classification{Class: None, Source: SourceNone}},
		{
			name: "RequestFailedError with known code",
			err:  NewRequestFailedError("req-1", outOfResourcesMsg),
			want: capacity,
		},
		{
			name: "plain error from today's generated WaitForRequest",
			err:  errors.New("Request req-1 failed: " + outOfResourcesMsg),
			want: capacity,
		},
		{
			name: "wrapped RequestFailedError",
			err:  fmt.Errorf("creating server: %w", NewRequestFailedError("req-1", "[VDC-5-110] busy")),
			want: Classification{Class: ShortRetry, Code: "VDC-5-110", Source: SourceCode, Description: "race or concurrent transaction"},
		},
		{
			name: "unknown code falls back to default",
			err:  NewRequestFailedError("req-1", "[VDC-9-999] something new"),
			want: Classification{Class: Retry, Source: SourceDefault},
		},
		{
			name: "errorCode field with the full code",
			err:  apiErr(http.StatusUnprocessableEntity, body("VDC-5-101", "bad attribute")),
			want: Classification{Class: Terminal, Code: "VDC-5-101", HTTPStatus: 422, Source: SourceCode, Description: "bad parameter"},
		},
		{
			name: "known code takes precedence over HTTP status",
			err:  apiErr(http.StatusServiceUnavailable, body("", outOfResourcesMsg)),
			resp: apiResp(http.StatusServiceUnavailable, http.Header{"Retry-After": {"5"}}),
			want: func() Classification { cl := withStatus(capacity, 503); cl.RetryAfter = 5 * time.Second; return cl }(),
		},
		{
			name: "most severe code wins",
			err:  apiErr(http.StatusBadRequest, `{"messages":[{"errorCode":"VDC-5-110"},{"errorCode":"VDC-5-1030"},{"errorCode":"VDC-5-601"}]}`),
			want: Classification{Class: Terminal, Code: "VDC-5-1030", HTTPStatus: 400, Source: SourceCode, Description: "limit exceeded"},
		},
		{
			name: "value GenericOpenAPIError",
			err:  *apiErr(http.StatusConflict, body("VDC-5-110", "concurrent")),
			want: Classification{Class: ShortRetry, Code: "VDC-5-110", HTTPStatus: 409, Source: SourceCode, Description: "race or concurrent transaction"},
		},
		{
			name: "Classified error is returned as is",
			err:  fmt.Errorf("wrapped: %w", classifiedErr{Classification{Class: Terminal, Source: SourceFailureMemory}}),
			want: Classification{Class: Terminal, Source: SourceFailureMemory},
		},
		{
			name: "422 without known code",
			err:  apiErr(http.StatusUnprocessableEntity, body("99999", "bad")),
			want: Classification{Class: Terminal, HTTPStatus: 422, Source: SourceHTTPStatus},
		},
		{
			name: "429 with Retry-After",
			err:  apiErr(http.StatusTooManyRequests, ""),
			resp: apiResp(http.StatusTooManyRequests, http.Header{"Retry-After": {"30"}}),
			want: Classification{Class: Retry, RetryAfter: 30 * time.Second, HTTPStatus: 429, Source: SourceHTTPStatus},
		},
		{
			name: "503 with invalid Retry-After",
			err:  apiErr(http.StatusServiceUnavailable, ""),
			resp: apiResp(http.StatusServiceUnavailable, http.Header{"Retry-After": {"soon"}}),
			want: Classification{Class: Retry, HTTPStatus: 503, Source: SourceHTTPStatus},
		},
		{
			name: "500",
			err:  apiErr(http.StatusInternalServerError, "not json"),
			want: Classification{Class: Retry, HTTPStatus: 500, Source: SourceHTTPStatus},
		},
		{
			name: "status taken from response when error has none",
			err:  errors.New("boom"),
			resp: apiResp(http.StatusForbidden, nil),
			want: Classification{Class: Terminal, HTTPStatus: 403, Source: SourceHTTPStatus},
		},
		{
			name: "404 is left to the default",
			err:  apiErr(http.StatusNotFound, ""),
			want: Classification{Class: Retry, HTTPStatus: 404, Source: SourceDefault},
		},
		{
			name: "context deadline",
			err:  fmt.Errorf("waiting for request: %w", context.DeadlineExceeded),
			want: Classification{Class: Retry, Source: SourceContext},
		},
		{
			name: "unrecognised error",
			err:  errors.New("connection reset by peer"),
			want: Classification{Class: Retry, Source: SourceDefault},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, ClassifyResponse(tt.err, tt.resp))
		})
	}
}

func TestRetryAfterHTTPDate(t *testing.T) {
	when := time.Now().Add(2 * time.Minute).UTC().Format(http.TimeFormat)
	d, ok := RetryAfterHeader(apiResp(http.StatusServiceUnavailable, http.Header{"Retry-After": {when}}))
	assert.True(t, ok)
	assert.InDelta(t, 2*time.Minute, d, float64(5*time.Second))

	past := time.Now().Add(-time.Minute).UTC().Format(http.TimeFormat)
	_, ok = RetryAfterHeader(apiResp(http.StatusServiceUnavailable, http.Header{"Retry-After": {past}}))
	assert.False(t, ok)
	_, ok = RetryAfterHeader(nil)
	assert.False(t, ok)
}

func TestRegisterValidation(t *testing.T) {
	c, err := NewClassifier(nil)
	require.NoError(t, err)

	assert.Error(t, c.Register("", Rule{Class: Terminal}))
	assert.Error(t, c.Register("X", Rule{Class: None}))
	assert.Error(t, c.Register("X", Rule{Class: Class(99)}))
	assert.NoError(t, c.Register("X", Rule{Class: ShortRetry}))

	_, err = NewClassifier(map[string]Rule{"X": {}})
	assert.Error(t, err)
}

func TestOverrideDoesNotLeakIntoDefault(t *testing.T) {
	c, err := NewClassifier(map[string]Rule{"VDC-5-601": {Class: Terminal}})
	require.NoError(t, err)

	e := NewRequestFailedError("r", outOfResourcesMsg)
	assert.Equal(t, Terminal, c.Classify(e).Class)
	assert.Equal(t, BackoffThenStop, Classify(e).Class)
	assert.False(t, IsTerminal(e))
	assert.Equal(t, DefaultRules(), Default().Rules())
}

func TestDefaultRules(t *testing.T) {
	rules := DefaultRules()
	for code, r := range rules {
		assert.NoError(t, r.validate(), code)
		assert.NotEmpty(t, r.Description, code)
		// Keys must be entire codes as the API writes them, or they never match.
		assert.Equal(t, []string{code}, ParseCodes(code), "key %q is not a full upper-case code", code)
	}
	classes := map[Class][]string{
		Terminal: {"VDC-5-1030", "VDC-5-1912", "VDC-5-1971", "VDC-5-101"},
		BackoffThenStop: {"VDC-5-601", "VDC-5-607", "VDC-5-1090", "VDC-5-1091", "VDC-5-12", "VDC-5-10", "VDC-5-642",
			"VDC-5-1005", "VDC-5-1025", "VDC-5-1062", "VDC-5-1920", "VDC-5-614"},
		Retry:      {"VDC-5-1108", "VDC-5-1835", "VDC-5-1959"},
		ShortRetry: {"VDC-5-110"},
	}
	n := 0
	for class, codes := range classes {
		for _, code := range codes {
			assert.Equal(t, class, rules[code].Class, code)
			n++
		}
	}
	assert.Len(t, rules, n)
}

func TestRequestFailedError(t *testing.T) {
	e := NewRequestFailedError("req-1", outOfResourcesMsg)
	assert.Equal(t, "Request req-1 failed: "+outOfResourcesMsg, e.Error())
	assert.Equal(t, []string{"VDC-5-601"}, e.Codes)
	assert.Equal(t, "VDC-5-601", e.Code())

	empty := NewRequestFailedError("", "")
	assert.Equal(t, "Request <none> failed: <none>", empty.Error())
	assert.Empty(t, empty.Code())
}

func TestCodes(t *testing.T) {
	assert.Nil(t, Codes(nil))
	assert.Equal(t, []string{"VDC-1-2", "ABC-10-20"}, ParseCodes("x [VDC-1-2] y ABC-10-20 VDC-1-2 vdc-1-3 A-1-4"))

	err := fmt.Errorf("wrapped: %w", apiErr(http.StatusBadRequest, body("100", "[VDC-1-2] bad")))
	assert.Equal(t, []string{"100", "VDC-1-2"}, Codes(err), "as written")
}

func TestOnlyTheEntireCodeMatches(t *testing.T) {
	for _, msg := range []string{
		"[VDC-3-601] other prefix",
		"[vdc-5-601] other case",
		"601",
	} {
		cl := Classify(errors.New(msg))
		assert.Equal(t, SourceDefault, cl.Source, msg)
		assert.Empty(t, cl.Code, msg)
	}

	bare := ClassifyResponse(apiErr(http.StatusConflict, body("614", "concurrent")), nil)
	assert.Equal(t, Classification{Class: Retry, HTTPStatus: 409, Source: SourceDefault}, bare,
		"a bare number in errorCode is not VDC-5-614")

	c, err := NewClassifier(map[string]Rule{"601": {Class: Terminal}})
	require.NoError(t, err)
	assert.Equal(t, BackoffThenStop, c.Classify(errors.New("[VDC-5-601] x")).Class, `"601" is its own key`)
	assert.Equal(t, Terminal, c.ClassifyResponse(apiErr(http.StatusConflict, body("601", "")), nil).Class)
}

func TestCodesMatchExactly(t *testing.T) {
	// VDC-5-101 is Terminal; codes that share its digits must not inherit that.
	for _, msg := range []string{
		"[VDC-5-1010] x", "VDC-5-1010", "VDC-5-1010: x", "(vdc-5-1010)", "VDC-5-10100", "VDC-5-1012",
	} {
		cl := Classify(errors.New(msg))
		assert.NotEqual(t, "VDC-5-101", cl.Code, msg)
		assert.NotEqual(t, Terminal, cl.Class, msg)
	}
	assert.Equal(t, []string{"VDC-5-1010"}, ParseCodes("[VDC-5-1010] x"))
	assert.Equal(t, []string{"VDC-5-1010"}, BodyCodes([]byte(`{"messages":[{"errorCode":"VDC-5-1010"}]}`)))
	assert.Equal(t, Terminal, Classify(errors.New("[VDC-5-101] x")).Class)

	// A digit run glued to letters is not a code at all, rather than a truncated one.
	assert.Empty(t, ParseCodes("VDC-5-1010abc"))
}

func TestBodyMessage(t *testing.T) {
	assert.Equal(t, "a; b", BodyMessage([]byte(`{"messages":[{"message":"a"},{"message":""},{"message":"b"}]}`)))
	assert.Empty(t, BodyMessage([]byte("nope")))
}

func TestClassString(t *testing.T) {
	for c, s := range map[Class]string{None: "None", Retry: "Retry", ShortRetry: "ShortRetry",
		BackoffThenStop: "BackoffThenStop", Terminal: "Terminal", Class(7): "Class(7)"} {
		assert.Equal(t, s, c.String())
	}
}
