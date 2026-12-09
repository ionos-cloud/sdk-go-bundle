// Package failmemory remembers failed IONOS Cloud API calls across calls, and
// refuses to send the same call again until a jittered, capped backoff window
// has passed.
//
// In-call retries only help within one SDK call. Callers that retry on their
// own schedule (Kubernetes reconcilers, Terraform, scripts in a loop) send the
// same failing call again and again, and during incidents that repeated load is
// most of the traffic. The memory sits in the HTTP transport, so it works for
// every product client without changes to generated code:
//
//	mem := failmemory.New(failmemory.Options{})
//	cfg.HTTPClient = &http.Client{Transport: mem.RoundTripper(cfg.HTTPClient.Transport)}
//
// A blocked call fails with a *BackoffError without reaching the network. It
// implements errclass.Classified, so errclass.Classify reports its class, code
// and the time left in RetryAfter.
//
// # What is remembered
//
// A failure is remembered under (contract, VDC, operation, error code):
//   - contract is the X-Contract-Number header, or else a hash of the
//     Authorization header, so different credentials never share entries;
//   - VDC is the datacenter ID in the path, if any;
//   - operation is the method and path with the datacenter ID replaced by
//     {datacenterId}; other IDs are kept, so a failure on one server does not
//     block calls on another;
//   - the error code is the one errclass matched.
//
// Only failures with an error code known to the classifier are remembered, plus
// asynchronous requests that end in FAILED. 404s, failures without a code, and
// failures with unknown codes are not, so normal "not found" checks and generic
// 5xx/429 handling are unaffected.
//
// For Terminal failures the key also includes a hash of the request body: a
// rejected request says nothing about a different one, so one bad request does
// not block valid ones on the same operation. Other classes (capacity,
// throttling, maintenance, races) are about the target, not the request, and
// block the operation regardless of the body.
//
// # Asynchronous requests
//
// Most IONOS Cloud writes return 202 and fail later, when the request is
// polled. When a call returns a Location header pointing at
// /requests/{id}/status, the memory links that request ID to the call. When a
// later poll of that status reports FAILED, the failure is remembered both for
// the poll (so a caller that keeps polling a dead request is throttled) and for
// the original call (so re-sending it is throttled too). DONE clears both.
//
// The 202 itself does not clear the original call's entries: the call has only
// been accepted, not succeeded. Clearing there would reset the failure count
// every time the caller re-sends a call that keeps failing asynchronously, so
// the window would never grow and the call would never be given up on.
//
// # Backoff window
//
// After the n-th consecutive failure of a key the window is d/2 + rand*d/2 with
// d = min(Policy.Max, Policy.Base*2^(n-1)), never longer than
// Options.MaxWindow (15 minutes by default). A Retry-After header longer than
// that window extends it, up to MaxWindow. A successful call on the same
// (contract, VDC, operation) clears its entries, except an accepted
// asynchronous one, whose entries are cleared when its request reaches DONE
// (see above). After Policy.GiveUpAfter of
// consecutive failures the BackoffError reports GaveUp and errclass.Terminal;
// the memory still lets one call through per window so recovery is noticed.
//
// # In-call retries
//
// Requests whose context is marked as an in-call retry attempt
// (shared.WithRetryAttempt with n > 0) are never blocked, only recorded, so the
// memory does not cut short retry.DoWithApplicationRetry's own retries.
//
// # Logging and hooks
//
// At the SDK's Debug log level the memory logs the first failure of a call, the
// point where it gives up on a call, and every call it blocks. Callers that want
// these in their own logger or metrics (for example to report give-ups as
// warnings) can set Options.OnBlock and Options.OnGiveUp.
package failmemory

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ionos-cloud/sdk-go-bundle/shared"
	"github.com/ionos-cloud/sdk-go-bundle/shared/errclass"
)

// ContractHeader is the request header that selects the contract.
const ContractHeader = "X-Contract-Number"

// Defaults for Options.
const (
	DefaultMaxWindow   = 15 * time.Minute
	DefaultForgetAfter = 30 * time.Minute
	DefaultRequestTTL  = 2 * time.Hour
	DefaultMaxEntries  = 10000
)

// Policy is the backoff for one errclass.Class.
type Policy struct {
	// Base is the window after the first failure, before jitter.
	Base time.Duration
	// Max caps the window, before jitter. Options.MaxWindow caps it too.
	Max time.Duration
	// GiveUpAfter is how long a key may keep failing before BackoffError
	// reports GaveUp. Zero means never.
	GiveUpAfter time.Duration
}

// DefaultPolicies returns the default policy for each class.
func DefaultPolicies() map[errclass.Class]Policy {
	return map[errclass.Class]Policy{
		errclass.Retry:      {Base: 5 * time.Second, Max: 15 * time.Minute},
		errclass.ShortRetry: {Base: time.Second, Max: 10 * time.Second, GiveUpAfter: 10 * time.Minute},
		// Production data shows most BackoffThenStop codes recovering within a
		// day (VDC-5-601: 43% within an hour, 79% within a day), so do not
		// give up before then. The 15-minute window cap keeps calls spaced out.
		errclass.BackoffThenStop: {Base: 30 * time.Second, Max: 15 * time.Minute, GiveUpAfter: 24 * time.Hour},
		errclass.Terminal:        {Base: time.Minute, Max: 15 * time.Minute},
	}
}

// Options configures a Memory. The zero value uses the defaults.
type Options struct {
	// Classifier classifies failures. Nil uses errclass.Default().
	Classifier *errclass.Classifier
	// Policies overrides DefaultPolicies per class. Fields left zero keep the
	// default.
	Policies map[errclass.Class]Policy
	// MaxWindow caps every backoff window. Default DefaultMaxWindow.
	MaxWindow time.Duration
	// ForgetAfter is how long after its window an entry is kept. A failure
	// after that starts counting from one again. Default DefaultForgetAfter.
	ForgetAfter time.Duration
	// RequestTTL is how long an asynchronous request ID stays linked to the
	// call that created it. Default DefaultRequestTTL.
	RequestTTL time.Duration
	// MaxEntries bounds the number of remembered failures and of linked
	// request IDs, each. Default DefaultMaxEntries.
	MaxEntries int

	// OnBlock, if set, is called each time the memory refuses to send a call,
	// with the error the call fails with.
	OnBlock func(*BackoffError)
	// OnGiveUp, if set, is called once when a call has kept failing for longer
	// than its class policy's GiveUpAfter. Its argument describes the
	// remembered failure, with GaveUp set. It is called again only if the call
	// gives up again after a success or after being forgotten.
	OnGiveUp func(*BackoffError)

	// Hooks are called synchronously, without the memory's lock held, from the
	// goroutine sending the request. They must not block.

	// Now and Rand replace time.Now and rand.Float64, for tests.
	Now  func() time.Time
	Rand func() float64
}

// Memory remembers failed calls. It is safe for concurrent use.
type Memory struct {
	classifier  *errclass.Classifier
	policies    map[errclass.Class]Policy
	maxWindow   time.Duration
	forgetAfter time.Duration
	requestTTL  time.Duration
	maxEntries  int
	now         func() time.Time
	rand        func() float64
	onBlock     func(*BackoffError)
	onGiveUp    func(*BackoffError)

	mu       sync.Mutex
	scopes   map[scope]map[subKey]*entry
	entries  int
	requests map[string]origin
}

type scope struct {
	contract, vdc, operation string
}

type subKey struct {
	code, bodyHash string
}

type entry struct {
	class       errclass.Class
	code        string
	bodyHash    string
	failures    int
	first, last time.Time
	until       time.Time
	gaveUp      bool
	status      int
	message     string
}

type origin struct {
	scope    scope
	bodyHash string
	at       time.Time
}

// New returns an empty Memory.
func New(opts Options) *Memory {
	m := &Memory{
		classifier:  opts.Classifier,
		policies:    DefaultPolicies(),
		maxWindow:   opts.MaxWindow,
		forgetAfter: opts.ForgetAfter,
		requestTTL:  opts.RequestTTL,
		maxEntries:  opts.MaxEntries,
		now:         opts.Now,
		rand:        opts.Rand,
		onBlock:     opts.OnBlock,
		onGiveUp:    opts.OnGiveUp,
		scopes:      map[scope]map[subKey]*entry{},
		requests:    map[string]origin{},
	}
	if m.classifier == nil {
		m.classifier = errclass.Default()
	}
	for class, p := range opts.Policies {
		d := m.policies[class]
		if p.Base > 0 {
			d.Base = p.Base
		}
		if p.Max > 0 {
			d.Max = p.Max
		}
		if p.GiveUpAfter > 0 {
			d.GiveUpAfter = p.GiveUpAfter
		}
		m.policies[class] = d
	}
	if m.maxWindow <= 0 {
		m.maxWindow = DefaultMaxWindow
	}
	if m.forgetAfter <= 0 {
		m.forgetAfter = DefaultForgetAfter
	}
	if m.requestTTL <= 0 {
		m.requestTTL = DefaultRequestTTL
	}
	if m.maxEntries <= 0 {
		m.maxEntries = DefaultMaxEntries
	}
	if m.now == nil {
		m.now = time.Now
	}
	if m.rand == nil {
		m.rand = rand.Float64
	}
	return m
}

// BackoffError is returned instead of sending a call that failed recently.
type BackoffError struct {
	// Operation is the method and normalized path, e.g.
	// "POST /cloudapi/v6/datacenters/{datacenterId}/servers".
	Operation string
	// VDC is the datacenter ID, if any.
	VDC string
	// Code is the error code of the remembered failure ("" for an
	// asynchronous failure without a code).
	Code string
	// Class is the class of the remembered failure.
	Class errclass.Class
	// Failures is the number of consecutive failures.
	Failures int
	// FirstFailure is when the consecutive failures started.
	FirstFailure time.Time
	// Until is when the call will be let through again.
	Until time.Time
	// GaveUp is set once the failures have lasted longer than the class
	// policy's GiveUpAfter.
	GaveUp bool
	// LastStatus is the HTTP status of the last failure (200 for an
	// asynchronous request that FAILED).
	LastStatus int
	// LastMessage is the error message of the last failure.
	LastMessage string

	now func() time.Time
}

// Error implements error.
func (e *BackoffError) Error() string {
	code := e.Code
	if code == "" {
		code = "none"
	}
	verdict := "retry after " + e.Until.Format(time.RFC3339)
	if e.GaveUp {
		verdict = "giving up, failing since " + e.FirstFailure.Format(time.RFC3339) + "; next attempt allowed after " +
			e.Until.Format(time.RFC3339)
	}
	return fmt.Sprintf("not sending %s: same call failed %d time(s) (code %s, class %s): %s; %s",
		e.Operation, e.Failures, code, e.Class, e.LastMessage, verdict)
}

// Classification implements errclass.Classified. The class is Terminal once
// GaveUp is set, and RetryAfter is the time left in the window.
func (e *BackoffError) Classification() errclass.Classification {
	class := e.Class
	if e.GaveUp {
		class = errclass.Terminal
	}
	now := time.Now
	if e.now != nil {
		now = e.now
	}
	return errclass.Classification{
		Class:      class,
		RetryAfter: max(0, e.Until.Sub(now())),
		Code:       e.Code,
		HTTPStatus: e.LastStatus,
		Source:     errclass.SourceFailureMemory,
	}
}

// RoundTripper returns an http.RoundTripper that checks the memory before
// sending each request through next, and records the outcome. A nil next uses
// http.DefaultTransport.
func (m *Memory) RoundTripper(next http.RoundTripper) http.RoundTripper {
	if next == nil {
		next = http.DefaultTransport
	}
	return &roundTripper{mem: m, next: next}
}

type roundTripper struct {
	mem  *Memory
	next http.RoundTripper
}

func (rt *roundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := rt.mem.Check(req); err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	resp, err := rt.next.RoundTrip(req)
	rt.mem.Observe(req, resp, err)
	return resp, err
}

// Check returns a *BackoffError if req is the same call as one that failed
// recently and its window has not passed, and nil otherwise.
func (m *Memory) Check(req *http.Request) error {
	if shared.RetryAttempt(req.Context()) > 0 {
		return nil
	}
	be := m.check(req)
	if be == nil {
		return nil
	}
	shared.LogDebug(" failmemory: blocked %s: failed %d time(s) with %s, next attempt allowed in %s\n",
		be.Operation, be.Failures, describeFailure(be.LastStatus, be.Code, be.Class), roundWait(be.Until.Sub(m.now())))
	if m.onBlock != nil {
		m.onBlock(be)
	}
	return be
}

func (m *Memory) check(req *http.Request) *BackoffError {
	hash := bodyHash(req)

	m.mu.Lock()
	defer m.mu.Unlock()

	sc := m.scopeOf(req)
	now := m.now()
	var hit *entry
	for _, e := range m.scopes[sc] {
		if !now.Before(e.until) || (e.bodyHash != "" && e.bodyHash != hash) {
			continue
		}
		if hit == nil || e.until.After(hit.until) {
			hit = e
		}
	}
	if hit == nil {
		return nil
	}
	return m.backoffError(sc, hit)
}

// backoffError describes e. It must be called with m.mu held.
func (m *Memory) backoffError(sc scope, e *entry) *BackoffError {
	return &BackoffError{
		Operation:    sc.operation,
		VDC:          sc.vdc,
		Code:         e.code,
		Class:        e.class,
		Failures:     e.failures,
		FirstFailure: e.first,
		Until:        e.until,
		GaveUp:       e.gaveUp,
		LastStatus:   e.status,
		LastMessage:  e.message,
		now:          m.now,
	}
}

// Observe records the outcome of sending req. resp's body is left readable.
func (m *Memory) Observe(req *http.Request, resp *http.Response, err error) {
	if err != nil || resp == nil {
		return
	}
	if req.Method == http.MethodGet && resp.StatusCode == http.StatusOK && requestStatusID(req.URL.Path) != "" {
		m.observeRequestStatus(req, resp)
		return
	}
	switch {
	case resp.StatusCode < http.StatusBadRequest:
		var id string
		if loc := resp.Header.Get("Location"); loc != "" {
			if u, perr := url.Parse(loc); perr == nil {
				id = requestStatusID(u.Path)
			}
		}
		var hash string
		if id != "" {
			hash = bodyHash(req)
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		sc := m.scopeOf(req)
		if id == "" {
			m.clear(sc)
			return
		}
		// Accepted, not done: keep counting until the request reaches DONE.
		m.link(id, origin{scope: sc, bodyHash: hash, at: m.now()})
	case resp.StatusCode == http.StatusNotFound:
		return
	default:
		body := peekBody(resp)
		apiErr := shared.NewGenericOpenAPIError(resp.Status, body, nil, resp.StatusCode)
		cl := m.classifier.ClassifyResponse(apiErr, shared.NewAPIResponse(resp))
		if cl.Source != errclass.SourceCode {
			return
		}
		var hash string
		if cl.Class == errclass.Terminal {
			hash = bodyHash(req)
		}
		msg := errclass.BodyMessage(body)
		if msg == "" {
			msg = resp.Status
		}
		m.mu.Lock()
		gaveUp := m.record(m.scopeOf(req), hash, cl, resp.StatusCode, msg)
		m.mu.Unlock()
		m.notifyGiveUp(gaveUp)
	}
}

// requestStatus is the part of GET /requests/{id}/status that is needed.
type requestStatus struct {
	Metadata struct {
		Status  string `json:"status"`
		Message string `json:"message"`
	} `json:"metadata"`
}

func (m *Memory) observeRequestStatus(req *http.Request, resp *http.Response) {
	var st requestStatus
	if json.Unmarshal(peekBody(resp), &st) != nil {
		return
	}
	id := requestStatusID(req.URL.Path)
	switch st.Metadata.Status {
	case "DONE":
		m.mu.Lock()
		defer m.mu.Unlock()
		m.clear(m.scopeOf(req))
		if o, ok := m.requests[id]; ok {
			m.clear(o.scope)
			delete(m.requests, id)
		}
	case "FAILED":
		cl := m.classifier.Classify(errclass.NewRequestFailedError(id, st.Metadata.Message))
		msg := st.Metadata.Message
		if msg == "" {
			msg = "request " + id + " failed"
		}
		m.mu.Lock()
		gaveUp := m.record(m.scopeOf(req), "", cl, resp.StatusCode, msg)
		if o, ok := m.requests[id]; ok {
			hash := ""
			if cl.Class == errclass.Terminal {
				hash = o.bodyHash
			}
			if be := m.record(o.scope, hash, cl, resp.StatusCode, msg); be != nil {
				gaveUp = append(gaveUp, be...)
			}
		}
		m.mu.Unlock()
		m.notifyGiveUp(gaveUp)
	}
}

// notifyGiveUp calls OnGiveUp for each give-up. It must be called without
// m.mu held.
func (m *Memory) notifyGiveUp(gaveUp []*BackoffError) {
	if m.onGiveUp == nil {
		return
	}
	for _, be := range gaveUp {
		m.onGiveUp(be)
	}
}

// record records a failure of sc and, if the memory has just given up on it,
// returns the give-up for notifyGiveUp. It must be called with m.mu held.
func (m *Memory) record(sc scope, hash string, cl errclass.Classification, status int, msg string) []*BackoffError {
	now := m.now()
	sk := subKey{code: cl.Code, bodyHash: hash}
	entries := m.scopes[sc]
	if entries == nil {
		entries = map[subKey]*entry{}
		m.scopes[sc] = entries
	}
	e := entries[sk]
	if e == nil || now.After(e.until.Add(m.forgetAfter)) {
		if e == nil {
			m.entries++
		}
		e = &entry{first: now}
		entries[sk] = e
	}
	wasGaveUp := e.gaveUp
	e.failures++
	e.class, e.code, e.bodyHash = cl.Class, cl.Code, hash
	e.last, e.status, e.message = now, status, truncate(msg, 512)

	p := m.policies[cl.Class]
	d := m.window(p, e.failures)
	if cl.RetryAfter > d {
		d = min(cl.RetryAfter, m.maxWindow)
	}
	e.until = now.Add(d)
	e.gaveUp = p.GiveUpAfter > 0 && now.Sub(e.first) >= p.GiveUpAfter

	var gaveUp []*BackoffError
	switch {
	case e.gaveUp && !wasGaveUp:
		shared.LogDebug(" failmemory: giving up on %s: failing with %s since %s (%d failures); "+
			"letting one call through every %s\n",
			sc.operation, describeFailure(status, e.code, e.class), e.first.Format(time.RFC3339), e.failures, roundWait(d))
		gaveUp = []*BackoffError{m.backoffError(sc, e)}
	case e.failures == 1:
		shared.LogDebug(" failmemory: %s failed with %s, blocking repeats for %s\n",
			sc.operation, describeFailure(status, e.code, e.class), roundWait(d))
	}

	m.evict(now)
	return gaveUp
}

// window returns the jittered window after the n-th consecutive failure.
func (m *Memory) window(p Policy, n int) time.Duration {
	capped := min(p.Max, m.maxWindow)
	d := p.Base
	for i := 1; i < n && d < capped; i++ {
		d *= 2
	}
	d = min(d, capped)
	if d <= 0 {
		return 0
	}
	return d/2 + time.Duration(m.rand()*float64(d/2))
}

// clear must be called with m.mu held.
func (m *Memory) clear(sc scope) {
	if entries, ok := m.scopes[sc]; ok {
		m.entries -= len(entries)
		delete(m.scopes, sc)
	}
}

// link must be called with m.mu held.
func (m *Memory) link(id string, o origin) {
	m.requests[id] = o
	if len(m.requests) <= m.maxEntries {
		return
	}
	var oldestID string
	var oldest time.Time
	for rid, ro := range m.requests {
		if o.at.Sub(ro.at) > m.requestTTL {
			delete(m.requests, rid)
			continue
		}
		if oldestID == "" || ro.at.Before(oldest) {
			oldestID, oldest = rid, ro.at
		}
	}
	if len(m.requests) > m.maxEntries {
		delete(m.requests, oldestID)
	}
}

// evict must be called with m.mu held.
func (m *Memory) evict(now time.Time) {
	if m.entries <= m.maxEntries {
		return
	}
	var (
		oldestScope scope
		oldestKey   subKey
		oldest      *entry
	)
	for sc, entries := range m.scopes {
		for sk, e := range entries {
			if now.After(e.until.Add(m.forgetAfter)) {
				delete(entries, sk)
				m.entries--
				continue
			}
			if oldest == nil || e.last.Before(oldest.last) {
				oldestScope, oldestKey, oldest = sc, sk, e
			}
		}
		if len(entries) == 0 {
			delete(m.scopes, sc)
		}
	}
	if m.entries > m.maxEntries && oldest != nil {
		delete(m.scopes[oldestScope], oldestKey)
		m.entries--
		if len(m.scopes[oldestScope]) == 0 {
			delete(m.scopes, oldestScope)
		}
	}
}

// Len returns the number of remembered failures.
func (m *Memory) Len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.entries
}

// Reset forgets everything.
func (m *Memory) Reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.scopes = map[scope]map[subKey]*entry{}
	m.requests = map[string]origin{}
	m.entries = 0
}

var (
	datacenterRe    = regexp.MustCompile(`/datacenters/([^/]+)`)
	requestStatusRe = regexp.MustCompile(`/requests/([^/]+)/status/?$`)
)

func requestStatusID(path string) string {
	if m := requestStatusRe.FindStringSubmatch(path); m != nil {
		return m[1]
	}
	return ""
}

// scopeOf must be called with m.mu held, because a request status poll takes
// its VDC from the call that created the request.
func (m *Memory) scopeOf(req *http.Request) scope {
	vdc, path := normalizePath(req.URL.Path)
	sc := scope{contract: contractOf(req), vdc: vdc, operation: req.Method + " " + path}
	if vdc == "" {
		if id := requestStatusID(path); id != "" {
			if o, ok := m.requests[id]; ok {
				sc.vdc = o.scope.vdc
			}
		}
	}
	return sc
}

// OperationOf returns the operation req is remembered under, as reported in
// BackoffError.Operation: the method and the path without its query string or
// trailing slash, with the datacenter ID replaced by {datacenterId}, e.g.
// "POST /cloudapi/v6/datacenters/{datacenterId}/servers". Other IDs in the path
// are kept.
func OperationOf(req *http.Request) string {
	_, path := normalizePath(req.URL.Path)
	return req.Method + " " + path
}

// normalizePath returns the datacenter ID in path, if any, and path with it
// replaced by {datacenterId} and without a trailing slash.
func normalizePath(path string) (vdc, normalized string) {
	path = strings.TrimSuffix(path, "/")
	if loc := datacenterRe.FindStringSubmatchIndex(path); loc != nil {
		return path[loc[2]:loc[3]], path[:loc[2]] + "{datacenterId}" + path[loc[3]:]
	}
	return "", path
}

// describeFailure formats a failure for the log, e.g. "409 VDC-5-110
// (ShortRetry)", or "FAILED VDC-5-601 (BackoffThenStop)" for an asynchronous
// request that failed.
func describeFailure(status int, code string, class errclass.Class) string {
	s := strconv.Itoa(status)
	if status < http.StatusBadRequest {
		s = "FAILED"
	}
	if code != "" {
		s += " " + code
	}
	return s + " (" + class.String() + ")"
}

// roundWait rounds d for the log.
func roundWait(d time.Duration) time.Duration {
	if d >= time.Second {
		return d.Round(100 * time.Millisecond)
	}
	return d.Round(time.Millisecond)
}

// contractOf identifies the contract a request is made for, without keeping
// any credential: the contract header if set, or a hash of the credentials.
func contractOf(req *http.Request) string {
	if c := req.Header.Get(ContractHeader); c != "" {
		return c
	}
	if auth := req.Header.Get("Authorization"); auth != "" {
		sum := sha256.Sum256([]byte(auth))
		return "auth:" + hex.EncodeToString(sum[:8])
	}
	return ""
}

// maxBodyBytes bounds how much of a request or response body is read.
const maxBodyBytes = 1 << 20

func bodyHash(req *http.Request) string {
	if req.GetBody == nil {
		return ""
	}
	rc, err := req.GetBody()
	if err != nil || rc == nil {
		return ""
	}
	defer func() { _ = rc.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, io.LimitReader(rc, maxBodyBytes)); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// peekBody reads up to maxBodyBytes of resp's body and puts it back, so the
// caller can still read the whole body.
func peekBody(resp *http.Response) []byte {
	if resp.Body == nil || resp.Body == http.NoBody {
		return nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(body), resp.Body), resp.Body}
	return body
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
