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
// For Terminal failures the key also includes a hash of the request's query
// parameters and body: a rejected request says nothing about a different one, so
// one bad request (an invalid body, depth or filter) does not block valid ones on
// the same operation. A Terminal failure of a request whose body cannot be read
// again (no http.Request.GetBody) is not remembered. The query is part of that hash only; the operation, as
// logged and reported, never includes it. Other classes (capacity, throttling,
// maintenance, races) are about the target, not the request, and block the
// operation regardless of the query and body.
//
// # Asynchronous requests
//
// Most IONOS Cloud writes return 202 and fail later, when the request is
// polled. When a call returns a Location header pointing at
// /requests/{id}/status, the memory links that request ID to the call. When a
// later poll of that status reports FAILED, the failure is remembered for the
// original call, so re-sending it is throttled. Polling the same request again
// does not count the failure twice. DONE clears the entries the original call's
// success disproves (see Backoff window), even after FAILED: a request seen FAILED can still end DONE. Polls themselves are never blocked: their answer
// is cheap and does not change, and a caller re-reading it should see the real
// status. A FAILED request whose call is unknown (sent by another process, or
// its link evicted) is not remembered.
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
// (contract, VDC, operation) clears the entries it disproves: every entry about
// the target, whatever its body, and the Terminal entry of the same query and
// body. Terminal entries of other requests are kept, since a request that
// succeeds says nothing about a different one that was rejected. An accepted
// asynchronous call clears them only when its request reaches DONE (see
// above). After Policy.GiveUpAfter of
// consecutive failures the BackoffError reports GaveUp and errclass.Terminal;
// the memory still lets one call through per window so recovery is noticed.
//
// # Recovery probe
//
// When a window passes, only the first call is sent: it probes whether the
// failure is over. Other calls of the same operation are blocked until the
// probe's outcome is known, or for one more window at most, so a burst of
// waiting callers does not all reach a target that may still be failing. The
// probe of an asynchronous call lasts until its request is DONE or FAILED.
//
// Only the probe's own outcome ends its wait. A call let through without being
// the probe, because the remembered failure is about a different request or
// because it is an in-call retry attempt, cannot let another call through:
// each call carries the ID of the probe it holds, if any, from before it is
// sent to its outcome.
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

// ResolvePolicies returns DefaultPolicies with overrides applied. Fields left
// zero in an override keep the default.
func ResolvePolicies(overrides map[errclass.Class]Policy) map[errclass.Class]Policy {
	policies := DefaultPolicies()
	for class, o := range overrides {
		p := policies[class]
		if o.Base > 0 {
			p.Base = o.Base
		}
		if o.Max > 0 {
			p.Max = o.Max
		}
		if o.GiveUpAfter > 0 {
			p.GiveUpAfter = o.GiveUpAfter
		}
		policies[class] = p
	}
	return policies
}

// Window returns the jittered window after the n-th consecutive failure:
// d/2 + r*d/2 with d = min(Max, Base*2^(n-1)). r is a random number in [0, 1).
func (p Policy) Window(n int, r float64) time.Duration {
	d := p.Base
	for i := 1; i < n && d < p.Max; i++ {
		d *= 2
	}
	d = min(d, p.Max)
	if d <= 0 {
		return 0
	}
	return d/2 + time.Duration(r*float64(d/2))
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
	// call that created it. A poll of an older request neither clears nor
	// records anything for that call: its outcome is too old to say anything
	// about the call now. Default DefaultRequestTTL.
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

	mu        sync.Mutex
	scopes    map[scope]map[subKey]*entry
	entries   int
	requests  map[string]origin
	lastProbe probeID
}

type scope struct {
	contract, vdc, operation string
}

// subKey identifies a remembered failure within its scope: the error code, and
// for Terminal failures the request hash ("" otherwise).
type subKey struct {
	code, reqHash string
}

// entry is the failure state of one subKey.
type entry struct {
	class       errclass.Class
	failures    int
	first, last time.Time
	until       time.Time
	// probeUntil is when the lease of the recovery probe in flight ends, if
	// one is, and probe is the ID of that probe: see lookup.
	probeUntil time.Time
	probe      probeID
	gaveUp     bool
	status     int
	message    string
}

type origin struct {
	scope   scope
	reqHash string
	// probe is the probe the call that started the request held, if any: it
	// holds it until the request is DONE or FAILED.
	probe probeID
	// failed is set once the request has been seen FAILED and its failure
	// recorded, so that polling it again does not count the failure twice.
	failed bool
	at     time.Time
}

// New returns an empty Memory.
func New(opts Options) *Memory {
	m := &Memory{
		classifier:  opts.Classifier,
		policies:    ResolvePolicies(opts.Policies),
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
	if m.maxWindow <= 0 {
		m.maxWindow = DefaultMaxWindow
	}
	for class, p := range m.policies {
		p.Max = min(p.Max, m.maxWindow)
		m.policies[class] = p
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
	probe, err := rt.mem.check(req)
	if err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	resp, err := rt.next.RoundTrip(req)
	rt.mem.observe(req, probe, resp, err)
	return resp, err
}

// probeID names the recovery probe a call holds (see lookup). Zero holds none.
type probeID uint64

// check returns a *BackoffError if req is the same call as one that failed
// recently and its window has not passed. Otherwise req may be sent, and the
// probeID says whether it is the recovery probe of a remembered failure; pass
// it to observe with req's outcome.
func (m *Memory) check(req *http.Request) (probeID, error) {
	if shared.RetryAttempt(req.Context()) > 0 || isStatusPoll(req) {
		return 0, nil
	}
	probe, be := m.lookupRequest(req)
	if be == nil {
		return probe, nil
	}
	shared.LogDebug(" failmemory: blocked %s: failed %d time(s) with %s, next attempt allowed in %s\n",
		be.Operation, be.Failures, describeFailure(be.LastStatus, be.Code, be.Class), roundWait(be.Until.Sub(m.now())))
	if m.onBlock != nil {
		m.onBlock(be)
	}
	return 0, be
}

// lookupRequest is lookup for req, hashing req only when an entry depends on it.
func (m *Memory) lookupRequest(req *http.Request) (probeID, *BackoffError) {
	sc := scopeOf(req)
	probe, be, needHash := m.lookup(sc, nil)
	if !needHash {
		return probe, be
	}
	// Hash the request only when an entry depends on it, and outside the lock.
	hash := requestHash(req)
	probe, be, _ = m.lookup(sc, &hash)
	return probe, be
}

// lookup returns the error for sc if a call must not be sent now, or nil.
//
// Once the window of a remembered failure has passed, the first caller is let
// through as the recovery probe and holds a lease one window long, on every
// entry it matched whose window has passed; the other callers are blocked until
// the probe's outcome is known (see observe and release) or the lease runs out.
// So a failing target gets one call per window, however many callers are
// waiting for it. The returned probeID names the lease, so that only the probe's
// outcome ends it.
func (m *Memory) lookup(sc scope, hash *string) (probe probeID, be *BackoffError, needHash bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.now()
	var (
		hit      *entry
		hitKey   subKey
		hitUntil time.Time
		leased   []*entry
	)
	for sk, e := range m.scopes[sc] {
		if now.After(e.until.Add(m.forgetAfter)) {
			continue // forgotten
		}
		if sk.reqHash != "" {
			if hash == nil {
				return 0, nil, true
			}
			if sk.reqHash != *hash {
				continue
			}
		}
		until := e.until
		if e.probeUntil.After(until) {
			until = e.probeUntil
		}
		if !now.Before(until) {
			leased = append(leased, e)
			continue
		}
		if hit == nil || until.After(hitUntil) {
			hit, hitKey, hitUntil = e, sk, until
		}
	}
	if hit != nil {
		return 0, m.backoffError(sc, hitKey, hit, hitUntil), false
	}
	if len(leased) == 0 {
		return 0, nil, false
	}
	m.lastProbe++
	probe = m.lastProbe
	for _, e := range leased {
		e.probeUntil = now.Add(e.until.Sub(e.last))
		e.probe = probe
	}
	return probe, nil, false
}

// backoffError describes the entry e of sk in sc, blocking calls until until.
// It must be called with m.mu held.
func (m *Memory) backoffError(sc scope, sk subKey, e *entry, until time.Time) *BackoffError {
	return &BackoffError{
		Operation:    sc.operation,
		VDC:          sc.vdc,
		Code:         sk.code,
		Class:        e.class,
		Failures:     e.failures,
		FirstFailure: e.first,
		Until:        until,
		GaveUp:       e.gaveUp,
		LastStatus:   e.status,
		LastMessage:  e.message,
		now:          m.now,
	}
}

// observe records the outcome of sending req. probe is what check returned for
// req. resp's body is left readable.
//
// If req is the recovery probe of a remembered failure (see lookup), every
// outcome ends its lease: a success clears the entries it probed (see
// succeeded), a remembered failure
// starts a new window, and anything else (a transport error, a 404, a failure
// without a known code) releases the lease so the next call is let through.
// The exception is a call accepted as an asynchronous request: its lease lasts
// until the request is DONE or FAILED, or until it runs out if nobody polls the
// request. The outcome of a call that is not the probe ends no lease.
func (m *Memory) observe(req *http.Request, probe probeID, resp *http.Response, err error) {
	if err != nil || resp == nil {
		m.release(scopeOf(req), probe)
		return
	}
	if isStatusPoll(req) {
		// A poll is never remembered as a failure of its own; only a 200 says
		// anything, about the call that started the request.
		if resp.StatusCode == http.StatusOK {
			m.observeRequestStatus(req, resp)
		}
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
		sc := scopeOf(req)
		if id == "" {
			m.succeeded(sc, req)
			return
		}
		// Accepted, not done: keep counting until the request reaches DONE.
		hash := requestHash(req)
		m.mu.Lock()
		m.link(id, origin{scope: sc, reqHash: hash, probe: probe, at: m.now()})
		m.mu.Unlock()
	case resp.StatusCode == http.StatusNotFound:
		m.release(scopeOf(req), probe)
	default:
		body := peekBody(resp)
		apiErr := shared.NewGenericOpenAPIError(resp.Status, body, nil, resp.StatusCode)
		cl := m.classifier.ClassifyResponse(apiErr, shared.NewAPIResponse(resp))
		if cl.Source != errclass.SourceCode {
			m.release(scopeOf(req), probe)
			return
		}
		var hash string
		if cl.Class == errclass.Terminal {
			if hash = requestHash(req); hash == "" {
				m.release(scopeOf(req), probe)
				logUnidentified(OperationOf(req), cl)
				return
			}
		}
		msg := errclass.BodyMessage(body)
		if msg == "" {
			msg = resp.Status
		}
		sc := scopeOf(req)
		m.mu.Lock()
		gaveUp := m.record(sc, probe, hash, cl, resp.StatusCode, msg)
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
		if o, ok := m.origin(id); ok {
			m.clearSucceeded(o.scope, &o.reqHash)
			delete(m.requests, id)
		}
	case "FAILED":
		// The failure belongs to the call that started the request, not to the
		// poll, and is counted once however often the request is polled. The
		// link is kept, so that a later DONE for the same request still clears it.
		m.mu.Lock()
		o, ok := m.origin(id)
		if !ok {
			m.mu.Unlock()
			shared.LogDebug(" failmemory: request %s FAILED, but the call that started it is unknown: not remembered\n", id)
			return
		}
		if o.failed {
			m.mu.Unlock()
			return
		}
		o.failed = true
		m.requests[id] = o
		cl := m.classifier.Classify(errclass.NewRequestFailedError(id, st.Metadata.Message))
		msg := st.Metadata.Message
		if msg == "" {
			msg = "request " + id + " failed"
		}
		hash := ""
		if cl.Class == errclass.Terminal {
			if hash = o.reqHash; hash == "" {
				m.releaseLocked(o.scope, o.probe)
				m.mu.Unlock()
				logUnidentified(o.scope.operation, cl)
				return
			}
		}
		gaveUp := m.record(o.scope, o.probe, hash, cl, resp.StatusCode, msg)
		m.mu.Unlock()
		m.notifyGiveUp(gaveUp)
	}
}

// notifyGiveUp calls OnGiveUp with be, if be is not nil. It must be called
// without m.mu held.
func (m *Memory) notifyGiveUp(be *BackoffError) {
	if be == nil || m.onGiveUp == nil {
		return
	}
	m.onGiveUp(be)
}

// record records a failure of sc, sent as probe, and, if the memory has just
// given up on it, returns the give-up for notifyGiveUp, or nil. Each call
// updates one entry, so it gives up at most once. It must be called with m.mu
// held.
func (m *Memory) record(sc scope, probe probeID, hash string, cl errclass.Classification, status int,
	msg string,
) *BackoffError {
	now := m.now()
	m.releaseLocked(sc, probe) // the probe's outcome is known
	sk := subKey{code: cl.Code, reqHash: hash}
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
	e.class = cl.Class
	e.last, e.status, e.message = now, status, truncate(msg, 512)

	p := m.policies[cl.Class]
	d := p.Window(e.failures, m.rand())
	if cl.RetryAfter > d {
		d = min(cl.RetryAfter, m.maxWindow)
	}
	e.until = now.Add(d)
	e.gaveUp = p.GiveUpAfter > 0 && now.Sub(e.first) >= p.GiveUpAfter

	var gaveUp *BackoffError
	switch {
	case e.gaveUp && !wasGaveUp:
		shared.LogDebug(" failmemory: giving up on %s: failing with %s since %s (%d failures); "+
			"letting one call through every %s\n",
			sc.operation, describeFailure(status, sk.code, e.class), e.first.Format(time.RFC3339), e.failures, roundWait(d))
		gaveUp = m.backoffError(sc, sk, e, e.until)
	case e.failures == 1:
		shared.LogDebug(" failmemory: %s failed with %s, blocking repeats for %s\n",
			sc.operation, describeFailure(status, sk.code, e.class), roundWait(d))
	}

	m.evict(now)
	return gaveUp
}

// release ends the lease probe holds on entries of sc, if any, so the next
// call is let through. Leases held by other probes are kept.
func (m *Memory) release(sc scope, probe probeID) {
	if probe == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.releaseLocked(sc, probe)
}

// releaseLocked is release with m.mu held.
func (m *Memory) releaseLocked(sc scope, probe probeID) {
	if probe == 0 {
		return
	}
	for _, e := range m.scopes[sc] {
		if e.probe == probe {
			e.probeUntil, e.probe = time.Time{}, 0
		}
	}
}

// succeeded clears the entries of sc that req, which has just succeeded,
// disproves (see clearSucceeded), hashing req only when an entry depends on it.
func (m *Memory) succeeded(sc scope, req *http.Request) {
	m.mu.Lock()
	needHash := m.clearSucceeded(sc, nil)
	m.mu.Unlock()
	if !needHash {
		return
	}
	// Hash the request only when an entry depends on it, and outside the lock.
	hash := requestHash(req)
	m.mu.Lock()
	m.clearSucceeded(sc, &hash)
	m.mu.Unlock()
}

// clearSucceeded clears the entries of sc that a successful call with request
// hash *hash disproves: every entry about the target (no request hash) and the
// Terminal entry of the same request. Terminal entries of other requests are
// kept, with any lease on them: a request that succeeds says nothing about a
// different one that was rejected. If hash is nil and sc has a Terminal entry,
// it clears nothing and reports needHash. It must be called with m.mu held.
func (m *Memory) clearSucceeded(sc scope, hash *string) (needHash bool) {
	entries := m.scopes[sc]
	if hash == nil {
		for sk := range entries {
			if sk.reqHash != "" {
				return true
			}
		}
	}
	for sk := range entries {
		if sk.reqHash == "" || sk.reqHash == *hash {
			delete(entries, sk)
			m.entries--
		}
	}
	if len(entries) == 0 {
		delete(m.scopes, sc)
	}
	return false
}

// origin returns the call that created request id, unless it is unknown or
// linked longer than RequestTTL ago, in which case the link is dropped. It must
// be called with m.mu held.
func (m *Memory) origin(id string) (origin, bool) {
	o, ok := m.requests[id]
	if ok && m.now().Sub(o.at) > m.requestTTL {
		delete(m.requests, id)
		return origin{}, false
	}
	return o, ok
}

// link must be called with m.mu held. Expired links are dropped when they are
// next used or when the map is full, so it never holds more than MaxEntries.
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

// isStatusPoll reports whether req is a poll of GET /requests/{id}/status.
func isStatusPoll(req *http.Request) bool {
	return req.Method == http.MethodGet && requestStatusID(req.URL.Path) != ""
}

func requestStatusID(path string) string {
	if m := requestStatusRe.FindStringSubmatch(path); m != nil {
		return m[1]
	}
	return ""
}

// scopeOf returns the scope req is remembered under.
func scopeOf(req *http.Request) scope {
	vdc, path := normalizePath(req.URL.Path)
	return scope{contract: contractOf(req), vdc: vdc, operation: req.Method + " " + path}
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

// maxBodyBytes bounds how much of a response body is read.
const maxBodyBytes = 1 << 20

// logUnidentified logs a Terminal failure that is not remembered because the
// request that failed cannot be identified.
func logUnidentified(operation string, cl errclass.Classification) {
	shared.LogDebug(" failmemory: %s failed with %s (Terminal), but its body cannot be read again: not remembered\n",
		operation, cl.Code)
}

// requestHash fingerprints what a Terminal failure is about: req's query
// parameters, in canonical order, and its whole body; a request without a body
// has a fingerprint too. It returns "" if the body cannot be read again: such a
// Terminal failure is not remembered, since "" would match every request.
func requestHash(req *http.Request) string {
	if req.GetBody == nil && req.Body != nil && req.Body != http.NoBody {
		return ""
	}
	h := sha256.New()
	_, _ = io.WriteString(h, req.URL.Query().Encode()) // sorted by key
	h.Write([]byte{0})
	if req.GetBody != nil {
		rc, err := req.GetBody()
		if err != nil {
			return ""
		}
		if rc != nil {
			defer func() { _ = rc.Close() }()
			if _, err := io.Copy(h, rc); err != nil {
				return ""
			}
		}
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
