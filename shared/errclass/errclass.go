// Package errclass classifies IONOS Cloud API errors into how a caller should
// react to them.
//
// The API does not return this information itself, so the SDK keeps it: a
// table of known error codes, a fallback on the HTTP status code and the
// Retry-After header, and a conservative default for everything else. Unknown
// errors are classified as Retry, never Terminal, because wrongly giving up is
// worse than retrying slowly.
//
// Error codes are found in, in this order:
//   - a Classified error (e.g. failmemory.BackoffError), which is returned as is,
//   - a *RequestFailedError (an asynchronous request that ended in FAILED),
//   - the JSON body of a *shared.GenericOpenAPIError (messages[].errorCode and
//     codes embedded in messages[].message),
//   - the text of any other error, which covers the plain errors returned by
//     the generated WaitForRequest functions ("Request <id> failed: <message>").
//
// IONOS Cloud error codes all have the form "VDC-5-<n>". A code matches a rule
// only when the entire code is exactly equal to the rule's key: no prefix or
// suffix matching, no case folding, and no expansion of bare numbers. In text,
// a code is a whole token, so "VDC-5-1010" is never read as "VDC-5-101".
//
// Consumers can add or override codes without waiting for an SDK release, either
// on the package-level default classifier with Register, or on their own
// Classifier from NewClassifier.
package errclass

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ionos-cloud/sdk-go-bundle/shared"
)

// Class says how a caller should react to an error. Higher values are more
// severe; when an error carries several codes the most severe class wins.
type Class int

const (
	// None means there was no error.
	None Class = iota
	// Retry means the error is, or may be, transient: retry with backoff and
	// do not give up. This is the default for any error that is not otherwise
	// recognised.
	Retry
	// ShortRetry means a race or concurrent transaction: retry within seconds,
	// and give up after a few minutes.
	ShortRetry
	// BackoffThenStop means a condition that usually clears within minutes to
	// hours (capacity, limits, throttling, maintenance, evacuation): retry with
	// a capped, jittered backoff and give up eventually.
	BackoffThenStop
	// Terminal means retrying the identical call will not succeed. Something
	// has to change first (the request, limits, configuration), so the caller
	// should stop and surface the error.
	Terminal
)

// String implements fmt.Stringer.
func (c Class) String() string {
	switch c {
	case None:
		return "None"
	case Retry:
		return "Retry"
	case ShortRetry:
		return "ShortRetry"
	case BackoffThenStop:
		return "BackoffThenStop"
	case Terminal:
		return "Terminal"
	default:
		return "Class(" + strconv.Itoa(int(c)) + ")"
	}
}

// Rule is the classification of one error code.
type Rule struct {
	// Class is how to react to the code. It must not be None.
	Class Class
	// Description is a short human-readable explanation of the code.
	Description string
}

func (r Rule) validate() error {
	if r.Class < Retry || r.Class > Terminal {
		return fmt.Errorf("invalid class %s", r.Class)
	}
	return nil
}

// Source says what decided a Classification.
type Source string

const (
	// SourceNone is used for a nil error.
	SourceNone Source = ""
	// SourceCode means a known error code decided the classification.
	SourceCode Source = "code"
	// SourceHTTPStatus means the HTTP status code decided the classification.
	SourceHTTPStatus Source = "http-status"
	// SourceContext means the error was a context cancellation or deadline.
	SourceContext Source = "context"
	// SourceFailureMemory means the call was not sent because the same call
	// failed recently (see the failmemory package).
	SourceFailureMemory Source = "failure-memory"
	// SourceDefault means nothing recognisable was found.
	SourceDefault Source = "default"
)

// Classification is the result of classifying an error.
type Classification struct {
	Class Class
	// RetryAfter is the earliest time from now at which a retry makes sense,
	// when known: from a Retry-After header (also when a code decided the
	// class), or the remaining failure-memory window. Zero when unknown.
	RetryAfter time.Duration
	// Code is the error code that decided the classification, if any.
	Code string
	// HTTPStatus is the HTTP status code that was found, if any.
	HTTPStatus int
	// Source says what decided the classification.
	Source Source
	// Description is the matching Rule's description, if a code decided it.
	Description string
}

// Classified is implemented by errors that already know their classification.
// Classify returns it unchanged.
type Classified interface {
	error
	Classification() Classification
}

// DefaultRules returns a copy of the error codes the SDK knows about, keyed by
// the entire code exactly as the API reports it. The classes come from an
// analysis of production error data.
func DefaultRules() map[string]Rule {
	rules := map[string]Rule{}
	add := func(class Class, desc string, codes ...string) {
		for _, c := range codes {
			rules[c] = Rule{Class: class, Description: desc}
		}
	}
	add(Terminal, "limit exceeded", "VDC-5-1030")
	add(Terminal, "invalid configuration", "VDC-5-1912", "VDC-5-1971")
	add(Terminal, "bad parameter", "VDC-5-101")
	// Most of these recover within a day (VDC-5-601: 23% within 15 minutes,
	// 43% within an hour, 79% within a day), so they are not Terminal, but
	// they must not be hammered either.
	add(BackoffThenStop, "no free capacity", "VDC-5-601", "VDC-5-607")
	add(BackoffThenStop, "storage throttling", "VDC-5-1090", "VDC-5-1091")
	add(BackoffThenStop, "maintenance", "VDC-5-10", "VDC-5-12")
	add(BackoffThenStop, "evacuation in progress", "VDC-5-642")
	add(BackoffThenStop, "limit exceeded, usually clears within a day", "VDC-5-1005", "VDC-5-1025", "VDC-5-1062")
	add(BackoffThenStop, "configuration rejected, usually clears within a day", "VDC-5-1920")
	add(BackoffThenStop, "conflicting operation, usually clears within a day", "VDC-5-614")
	// These look permanent but mostly succeed on retry within 15 minutes
	// (VDC-5-1959: 91%, VDC-5-1835: 60%). Retry is also the default class; the
	// explicit rules document them and keep them from being made Terminal.
	add(Retry, "usually clears within 15 minutes", "VDC-5-1108", "VDC-5-1835", "VDC-5-1959")
	add(ShortRetry, "race or concurrent transaction", "VDC-5-110")
	return rules
}

// Classifier classifies errors using a table of error codes. It is safe for
// concurrent use.
type Classifier struct {
	mu    sync.RWMutex
	rules map[string]Rule
}

// NewClassifier returns a Classifier that starts from DefaultRules, with the
// given rules added on top (overriding defaults with the same code).
func NewClassifier(rules map[string]Rule) (*Classifier, error) {
	c := &Classifier{rules: DefaultRules()}
	for code, r := range rules {
		if err := c.Register(code, r); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// Register adds or replaces the rule for an error code. code is the entire
// code as the API reports it, e.g. "VDC-5-601"; it is matched exactly.
func (c *Classifier) Register(code string, r Rule) error {
	if code == "" {
		return errors.New("errclass: empty error code")
	}
	if err := r.validate(); err != nil {
		return fmt.Errorf("errclass: code %s: %w", code, err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rules[code] = r
	return nil
}

// Rules returns a copy of the classifier's current rules.
func (c *Classifier) Rules() map[string]Rule {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return maps.Clone(c.rules)
}

// Classify classifies err. It is ClassifyResponse without a response, so the
// Retry-After header is not available.
func (c *Classifier) Classify(err error) Classification {
	return c.ClassifyResponse(err, nil)
}

// ClassifyResponse classifies err, using resp (which may be nil) for the HTTP
// status code and the Retry-After header. Pass the *shared.APIResponse returned
// next to err by the SDK call.
//
// A known error code always takes precedence over the HTTP status. When several
// known codes are found, the most severe class wins.
func (c *Classifier) ClassifyResponse(err error, resp *shared.APIResponse) Classification {
	if err == nil {
		return Classification{Class: None, Source: SourceNone}
	}

	var classified Classified
	if errors.As(err, &classified) {
		return classified.Classification()
	}

	status := statusCode(err, resp)

	if cl, ok := c.classifyByCode(err); ok {
		cl.HTTPStatus = status
		cl.RetryAfter, _ = RetryAfterHeader(resp)
		return cl
	}

	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		// The caller gave up waiting; the operation itself may still succeed.
		return Classification{Class: Retry, HTTPStatus: status, Source: SourceContext}
	}

	return classifyByStatus(status, resp)
}

// classifyByCode returns the most severe rule matching one of err's codes; on a
// tie the first code wins. The codes are extracted before locking, and the
// rules are read under a single read lock so that one classification sees one
// consistent set of rules even while Register runs concurrently.
func (c *Classifier) classifyByCode(err error) (Classification, bool) {
	codes := Codes(err)

	c.mu.RLock()
	defer c.mu.RUnlock()

	// Valid rules are never None (see Rule.validate), so best.Class != None
	// means a rule matched.
	var best Classification
	for _, code := range codes {
		if r, ok := c.rules[code]; ok && r.Class > best.Class {
			best = Classification{Class: r.Class, Code: code, Source: SourceCode, Description: r.Description}
		}
	}
	return best, best.Class != None
}

// classifyByStatus classifies an HTTP status code. It is the last step of
// ClassifyResponse: status codes it has no opinion on, including 0 (no status
// at all), get the default classification, Retry with SourceDefault.
func classifyByStatus(status int, resp *shared.APIResponse) Classification {
	cl := Classification{HTTPStatus: status, Source: SourceHTTPStatus}
	switch status {
	case http.StatusTooManyRequests, http.StatusServiceUnavailable:
		cl.Class = Retry
		cl.RetryAfter, _ = RetryAfterHeader(resp)
	case http.StatusInternalServerError, http.StatusBadGateway, http.StatusGatewayTimeout:
		cl.Class = Retry
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden,
		http.StatusMethodNotAllowed, http.StatusNotAcceptable,
		http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType,
		http.StatusUnprocessableEntity:
		cl.Class = Terminal
	default:
		// 404 and 409 in particular depend on context (eventual consistency,
		// a locked resource), so they are left to the default.
		return Classification{Class: Retry, HTTPStatus: status, Source: SourceDefault}
	}
	return cl
}

// RetryAfterHeader parses the Retry-After header of resp, which is either a
// number of seconds or an HTTP date. It returns false when the header is
// missing, invalid or not in the future.
func RetryAfterHeader(resp *shared.APIResponse) (time.Duration, bool) {
	if resp == nil || resp.Response == nil {
		return 0, false
	}
	v := resp.Header.Get("Retry-After")
	if v == "" {
		return 0, false
	}
	if secs, err := strconv.Atoi(v); err == nil {
		if secs <= 0 {
			return 0, false
		}
		return time.Duration(secs) * time.Second, true
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d, true
		}
	}
	return 0, false
}

func statusCode(err error, resp *shared.APIResponse) int {
	if s := resp.SafeStatusCode(); s != 0 {
		return s
	}
	if apiErr, ok := asGenericOpenAPIError(err); ok {
		return apiErr.StatusCode()
	}
	return 0
}

func asGenericOpenAPIError(err error) (*shared.GenericOpenAPIError, bool) {
	var ptr *shared.GenericOpenAPIError
	if errors.As(err, &ptr) && ptr != nil {
		return ptr, true
	}
	var val shared.GenericOpenAPIError
	if errors.As(err, &val) {
		return &val, true
	}
	return nil, false
}

// codeRe matches whole IONOS error code tokens such as "VDC-5-601".
var codeRe = regexp.MustCompile(`\b[A-Z]{2,}-\d+-\d+\b`)

// ParseCodes returns the error codes found in s, as written, in order and
// without duplicates.
func ParseCodes(s string) []string {
	return dedupe(codeRe.FindAllString(s, -1))
}

// Codes returns the error codes carried by err, in order and without
// duplicates. See the package documentation for where they are looked for.
func Codes(err error) []string {
	if err == nil {
		return nil
	}
	var codes []string

	var reqErr *RequestFailedError
	if errors.As(err, &reqErr) && reqErr != nil {
		codes = append(codes, reqErr.Codes...)
	}

	if apiErr, ok := asGenericOpenAPIError(err); ok {
		codes = append(codes, BodyCodes(apiErr.Body())...)
	}

	codes = append(codes, ParseCodes(err.Error())...)
	return dedupe(codes)
}

// errorBody is the error body shared by the IONOS Cloud APIs:
//
//	{"httpStatus": 422, "messages": [{"errorCode": "...", "message": "..."}]}
type errorBody struct {
	Messages []struct {
		ErrorCode string `json:"errorCode"`
		Message   string `json:"message"`
	} `json:"messages"`
}

// BodyCodes returns the error codes in an IONOS Cloud API error body, as
// written: the messages[].errorCode values and the codes embedded in
// messages[].message.
func BodyCodes(body []byte) []string {
	if len(body) == 0 {
		return nil
	}
	var b errorBody
	if err := json.Unmarshal(body, &b); err != nil {
		return nil
	}
	var codes []string
	for _, m := range b.Messages {
		if m.ErrorCode != "" {
			codes = append(codes, m.ErrorCode)
		}
		codes = append(codes, ParseCodes(m.Message)...)
	}
	return dedupe(codes)
}

// BodyMessage returns the messages of an IONOS Cloud API error body joined by
// "; ", or "" if the body is not one.
func BodyMessage(body []byte) string {
	var b errorBody
	if json.Unmarshal(body, &b) != nil {
		return ""
	}
	msgs := make([]string, 0, len(b.Messages))
	for _, m := range b.Messages {
		if m.Message != "" {
			msgs = append(msgs, m.Message)
		}
	}
	return strings.Join(msgs, "; ")
}

func dedupe(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

// defaultClassifier is used by the package-level functions.
var defaultClassifier = func() *Classifier {
	c, err := NewClassifier(nil)
	if err != nil {
		panic(err) // DefaultRules is invalid: a programming error caught by tests.
	}
	return c
}()

// Default returns the package-level Classifier used by Classify,
// ClassifyResponse, IsTerminal and Register.
func Default() *Classifier {
	return defaultClassifier
}

// Register adds or replaces a rule on the package-level classifier.
func Register(code string, r Rule) error {
	return defaultClassifier.Register(code, r)
}

// Classify classifies err with the package-level classifier.
func Classify(err error) Classification {
	return defaultClassifier.Classify(err)
}

// ClassifyResponse classifies err and resp with the package-level classifier.
func ClassifyResponse(err error, resp *shared.APIResponse) Classification {
	return defaultClassifier.ClassifyResponse(err, resp)
}

// IsTerminal reports whether err is Terminal according to the package-level
// classifier.
func IsTerminal(err error) bool {
	return Classify(err).Class == Terminal
}
