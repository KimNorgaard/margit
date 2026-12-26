// Package faultproxy is an HTTP proxy for tests that sits between an S3 client
// and a real S3-compatible store and injects faults, such as a lost reply after
// the store applied a write. See docs/adr/0005-fault-proxy.md.
package faultproxy

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Op is the kind of S3 operation a request performs.
type Op int

// Operations. OpAny is the zero value and matches every operation in a Rule.
const (
	OpAny Op = iota
	OpGet
	OpPut
	OpList
	OpDelete
	OpOther
)

// Cond is the precondition a request carries.
type Cond int

// Conditions. CondAny is the zero value and matches every request in a Rule.
const (
	CondAny Cond = iota
	CondNone
	CondCreateOnly
	CondIfMatch
)

// maxMatchBody is the largest body that Rule.Body sees, the limit of a review
// node in docs/spec/04-formats.md.
const maxMatchBody = 16 << 10

// Rule injects Fault into requests that match Op, Key, Cond and Body. A zero
// field matches anything, and Key is a path.Match pattern, so * doesn't cross /.
type Rule struct {
	Op   Op
	Key  string
	Cond Cond

	// Body, if set, must return true for the request's body, and Op must be
	// OpPut. A body over 16 KiB or of undeclared length never matches. Body can
	// run for several requests, one at a time, and must not call the proxy.
	Body func([]byte) bool

	// Skip lets the first Skip matching requests through unchanged.
	Skip int

	// Times limits how often the rule fires. Zero means no limit.
	Times int

	Fault Fault

	// Held, if set, is called when Delay or DelayReply starts to hold a
	// request. The hold starts once it returns, so a test can block in it.
	Held func()
}

type kind int

const (
	pass kind = iota
	dropResponse
	delayReply
	failAfter
	fail
	delay
	truncate
	corrupt
)

// Fault is what a rule does to a request. DropResponse, DelayReply and
// FailAfter act only when the store replied 2xx, so they model a write that
// was applied but whose reply got lost or changed.
type Fault struct {
	kind   kind
	status int
	code   string
	d      time.Duration
	n      int
}

// DropResponse forwards the request, then closes the connection without
// replying.
func DropResponse() Fault { return Fault{kind: dropResponse} }

// DelayReply forwards the request, then holds the reply for d.
func DelayReply(d time.Duration) Fault { return Fault{kind: delayReply, d: d} }

// FailAfter forwards the request, then replaces the reply with an S3 error.
func FailAfter(status int, code string) Fault {
	return Fault{kind: failAfter, status: status, code: code}
}

// Fail replies with an S3 error without forwarding.
func Fail(status int, code string) Fault { return Fault{kind: fail, status: status, code: code} }

// Delay waits d, then forwards only if the client is still connected.
func Delay(d time.Duration) Fault { return Fault{kind: delay, d: d} }

// Truncate returns the first n bytes of a 2xx reply, with Content-Length n.
func Truncate(n int) Fault { return Fault{kind: truncate, n: n} }

// Corrupt flips one byte of a 2xx reply and keeps its length.
func Corrupt() Fault { return Fault{kind: corrupt} }

// Request is one entry in the proxy's log.
type Request struct {
	Op          Op
	Key         string
	Query       string
	IfMatch     string
	IfNoneMatch string

	// StoreStatus is the store's reply, or 0 when the request wasn't forwarded.
	StoreStatus int

	// ClientStatus is what the client got, or 0 when the connection was dropped.
	ClientStatus int

	// ETag is the store's, before any fault changed the reply.
	ETag string

	// Start is when the request arrived, and End when its outcome was decided.
	Start, End time.Time
}

type rule struct {
	Rule
	seen, fired int
}

// Proxy forwards requests to a store and applies rules to them.
type Proxy struct {
	tb      testing.TB
	srv     *httptest.Server
	backend *url.URL
	bucket  string
	client  *http.Client

	mu    sync.Mutex
	rules []*rule
	log   []Request
}

// New starts a proxy in front of the store at backend. Requests must be
// path-style, /<bucket>/<key>. The proxy stops when the test ends.
func New(tb testing.TB, backend, bucket string) *Proxy {
	tb.Helper()
	u, err := url.Parse(backend)
	if err != nil {
		tb.Fatalf("faultproxy: parse backend %q: %v", backend, err)
	}
	p := &Proxy{tb: tb, backend: u, bucket: bucket, client: &http.Client{
		// Redirects belong to the client, not the proxy.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	p.srv = httptest.NewServer(http.HandlerFunc(p.serve))
	tb.Cleanup(p.srv.Close)
	return p
}

// URL returns the address clients use instead of the store's.
func (p *Proxy) URL() string { return p.srv.URL }

// Add appends a rule. The first matching rule decides what happens to a
// request. A bad Key pattern, a negative Truncate, or Truncate or Corrupt on
// an operation other than GET fails the test, because such a rule would never
// fire. So does Held on a fault that holds nothing, and Body without OpPut.
func (p *Proxy) Add(r Rule) {
	p.tb.Helper()
	if _, err := path.Match(r.Key, ""); err != nil {
		p.tb.Fatalf("faultproxy: rule key %q: %v", r.Key, err)
		return
	}
	if r.Fault.kind == truncate && r.Fault.n < 0 {
		p.tb.Fatalf("faultproxy: Truncate(%d): n must not be negative", r.Fault.n)
		return
	}
	if (r.Fault.kind == truncate || r.Fault.kind == corrupt) && r.Op != OpAny && r.Op != OpGet {
		p.tb.Fatalf("faultproxy: Truncate and Corrupt act on GET only, not on Op %d", r.Op)
		return
	}
	if r.Held != nil && r.Fault.kind != delay && r.Fault.kind != delayReply {
		p.tb.Fatalf("faultproxy: Held needs Delay or DelayReply")
		return
	}
	if r.Body != nil && r.Op != OpPut {
		p.tb.Fatalf("faultproxy: Body needs OpPut, not Op %d", r.Op)
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rules = append(p.rules, &rule{Rule: r})
}

// Log returns a copy of every request seen so far.
func (p *Proxy) Log() []Request {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]Request(nil), p.log...)
}

// classify works out the S3 operation, the object key and the precondition.
// ListObjectsV2 is a GET with list-type=2, and its key is the prefix.
func (p *Proxy) classify(r *http.Request) (Op, string, Cond) {
	cond := CondNone
	switch {
	case r.Header.Get("If-None-Match") == "*":
		cond = CondCreateOnly
	case r.Header.Get("If-Match") != "":
		cond = CondIfMatch
	}
	key, inBucket := strings.CutPrefix(r.URL.Path, "/"+p.bucket+"/")
	switch {
	case r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2":
		return OpList, r.URL.Query().Get("prefix"), cond
	case !inBucket || key == "":
		return OpOther, "", cond
	case r.Method == http.MethodGet:
		return OpGet, key, cond
	case r.Method == http.MethodPut:
		return OpPut, key, cond
	case r.Method == http.MethodDelete:
		return OpDelete, key, cond
	}
	return OpOther, key, cond
}

// matches reports whether the rule applies to a request with a body of size
// bytes, or -1 if unknown. It leaves calling Body to pick. Truncate and Corrupt
// match only GET, so they don't use up Skip or shadow later rules.
func (r *rule) matches(op Op, key string, cond Cond, size int64) bool {
	if r.Op != OpAny && r.Op != op || r.Cond != CondAny && r.Cond != cond {
		return false
	}
	if (r.Fault.kind == truncate || r.Fault.kind == corrupt) && op != OpGet {
		return false
	}
	if r.Key != "" {
		if ok, err := path.Match(r.Key, key); err != nil || !ok {
			return false
		}
	}
	return r.Body == nil || size >= 0 && size <= maxMatchBody
}

// pick returns the rule for a request, or nil to forward it unchanged. A rule
// that is still skipping consumes the match and lets the request through. pick
// counts the rule as fired up front, so concurrent requests can't exceed
// Times. A fault that turns out not to apply calls release.
//
// A nil body is one that wasn't read. If the choice depends on it, pick changes
// nothing and returns true, and the caller reads the body and calls pick again.
func (p *Proxy) pick(op Op, key string, cond Cond, size int64, body []byte) (*rule, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, r := range p.rules {
		if !r.matches(op, key, cond, size) || r.Times > 0 && r.fired >= r.Times {
			continue
		}
		if r.Body != nil {
			if body == nil {
				return nil, true
			}
			if !r.Body(body) {
				continue
			}
		}
		r.seen++
		if r.seen <= r.Skip {
			return nil, false
		}
		r.fired++
		return r, false
	}
	return nil, false
}

func (p *Proxy) release(r *rule) {
	p.mu.Lock()
	r.fired--
	p.mu.Unlock()
}

// readBody returns the body of r, never nil, and leaves r ready to forward.
func readBody(r *http.Request) ([]byte, error) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, fmt.Errorf("faultproxy: read request: %w", err)
	}

	// The client sends any other empty body chunked, which S3 stores refuse.
	if r.Body != http.NoBody {
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	return body, nil
}

func (p *Proxy) serve(w http.ResponseWriter, r *http.Request) {
	op, key, cond := p.classify(r)
	e := Request{
		Op: op, Key: key, Query: r.URL.RawQuery,
		IfMatch: r.Header.Get("If-Match"), IfNoneMatch: r.Header.Get("If-None-Match"),
		Start: time.Now(),
	}
	// done logs the request before the client sees the outcome, so a test that
	// reads the log right after its call finds the entry.
	done := func(clientStatus int) {
		e.ClientStatus, e.End = clientStatus, time.Now()
		p.record(e)
	}
	rl, unread := p.pick(op, key, cond, r.ContentLength, nil)
	if unread {
		body, err := readBody(r)
		if err != nil {
			done(0)
			return
		}
		rl, _ = p.pick(op, key, cond, r.ContentLength, body)
	}
	var f Fault
	if rl != nil {
		f = rl.Fault
	}
	if f.kind == fail {
		rep := s3Error(f.status, f.code)
		done(rep.status)
		write(w, r, rep)
		return
	}
	if f.kind == delay {
		// The server notices a client that left only once the body is read.
		if _, err := readBody(r); err != nil {
			done(0)
			return
		}
		if !rl.hold(r) {
			done(0)
			return
		}
	}
	rep, err := p.forward(r)
	if err != nil {
		if rl != nil {
			p.release(rl)
		}
		done(http.StatusBadGateway)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	e.StoreStatus, e.ETag = rep.status, rep.header.Get("ETag")
	if rl != nil && !apply(f, rep) {
		p.release(rl)
		f = Fault{}
	}
	if f.kind == dropResponse {
		done(0)
		drop(w)
		return
	}
	if f.kind == delayReply && !rl.hold(r) {
		done(0)
		return
	}
	done(rep.status)
	write(w, r, rep)
}

// apply changes rep for the faults that act on the store's reply. It reports
// whether the fault applies.
func apply(f Fault, rep *reply) bool {
	ok := rep.status/100 == 2
	switch f.kind {
	case dropResponse, delayReply:
		return ok
	case failAfter:
		if ok {
			*rep = *s3Error(f.status, f.code)
		}
		return ok
	case truncate:
		if !ok || f.n >= len(rep.body) {
			return false
		}
		rep.body = rep.body[:f.n]
		return true
	case corrupt:
		if !ok || len(rep.body) == 0 {
			return false
		}
		rep.body = append([]byte(nil), rep.body...)
		rep.body[len(rep.body)/2] ^= 0xff
		return true
	case pass, fail, delay:
	}
	return true
}

func (p *Proxy) record(e Request) {
	p.mu.Lock()
	p.log = append(p.log, e)
	p.mu.Unlock()
}

// reply is a store response held in memory, so faults can change it.
type reply struct {
	status int
	header http.Header
	body   []byte
}

// forward sends r to the store. It keeps the client's Host header, because
// SigV4 signs it.
func (p *Proxy) forward(r *http.Request) (*reply, error) {
	u := *p.backend
	u.Path = r.URL.Path
	u.RawPath = r.URL.RawPath
	u.RawQuery = r.URL.RawQuery
	out, err := http.NewRequestWithContext(r.Context(), r.Method, u.String(), r.Body)
	if err != nil {
		return nil, fmt.Errorf("faultproxy: build request: %w", err)
	}
	out.Header = r.Header.Clone()
	out.Host = r.Host
	out.ContentLength = r.ContentLength
	resp, err := p.client.Do(out) // #nosec G704 -- The test passes the scheme and host to New. A request sets only the path and query, and the client follows no redirect.
	if err != nil {
		return nil, fmt.Errorf("faultproxy: forward: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("faultproxy: read reply: %w", err)
	}
	return &reply{status: resp.StatusCode, header: resp.Header, body: body}, nil
}

func write(w http.ResponseWriter, r *http.Request, rep *reply) {
	for k, v := range rep.header {
		w.Header()[k] = v
	}
	// A HEAD reply has no body but announces the object's length.
	if r.Method != http.MethodHead {
		w.Header().Set("Content-Length", strconv.Itoa(len(rep.body)))
	}
	w.WriteHeader(rep.status)
	_, _ = w.Write(rep.body) // #nosec G705 -- The proxy must return the reply of the store the test chose, or the test's injected fault, without escaping. It runs only inside a test.
}

// s3Error is an S3-style error reply, so the SDK classifies an injected error
// as it would a real one.
func s3Error(status int, code string) *reply {
	body := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>`+
		`<Error><Code>%s</Code><Message>injected by faultproxy</Message></Error>`, code)
	h := http.Header{"Content-Type": {"application/xml"}}
	return &reply{status: status, header: h, body: []byte(body)}
}

// hold calls Held and then waits out the rule's delay. It reports whether the
// client is still there.
func (r *rule) hold(req *http.Request) bool {
	if r.Held != nil {
		r.Held()
	}
	return sleep(req, r.Fault.d)
}

// sleep waits for d, or until the client goes away. It reports whether the
// client is still there.
func sleep(r *http.Request, d time.Duration) bool {
	select {
	case <-time.After(d):
		// Both cases can be ready, and select then picks either.
		return r.Context().Err() == nil
	case <-r.Context().Done():
		return false
	}
}

func drop(w http.ResponseWriter) {
	if hj, ok := w.(http.Hijacker); ok {
		if conn, _, err := hj.Hijack(); err == nil {
			_ = conn.Close()
			return
		}
	}
	// Without hijacking, aborting the handler still breaks the response.
	panic(http.ErrAbortHandler)
}
