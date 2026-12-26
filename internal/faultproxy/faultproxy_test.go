package faultproxy_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/faultproxy"
)

// backend is a minimal object store. PUT stores the body, GET returns it, and
// a GET with list-type=2 returns an empty listing.
type backend struct {
	mu      sync.Mutex
	objects map[string]string
	hosts   []string
}

func newBackend(t *testing.T) (*backend, string) {
	t.Helper()
	b := &backend{objects: map[string]string{}}
	srv := httptest.NewServer(http.HandlerFunc(b.serve))
	t.Cleanup(srv.Close)
	return b, srv.URL
}

func (b *backend) serve(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.hosts = append(b.hosts, r.Host)
	w.Header().Set("ETag", `"v"`)
	switch {
	case r.URL.Query().Get("list-type") == "2":
		_, _ = io.WriteString(w, "<ListBucketResult/>")
	case r.Method == http.MethodPut:
		body, _ := io.ReadAll(r.Body)
		b.objects[r.URL.Path] = string(body)
	case r.Method == http.MethodGet:
		body, ok := b.objects[r.URL.Path]
		if !ok {
			http.Error(w, "<Error><Code>NoSuchKey</Code></Error>", http.StatusNotFound)
			return
		}
		_, _ = io.WriteString(w, body)
	}
}

// stored returns the object at /bkt/k, the key the fault tests write.
func (b *backend) stored() (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	v, ok := b.objects["/bkt/k"]
	return v, ok
}

type reply struct {
	status int
	body   string
	err    error
}

func do(ctx context.Context, method, url, body string, header ...string) reply {
	req, err := http.NewRequestWithContext(ctx, method, url, strings.NewReader(body))
	if err != nil {
		return reply{err: err}
	}
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return reply{err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	return reply{status: resp.StatusCode, body: string(b), err: err}
}

func setup(t *testing.T, rules ...faultproxy.Rule) (*backend, *faultproxy.Proxy) {
	t.Helper()
	b, url := newBackend(t)
	p := faultproxy.New(t, url, "bkt")
	for _, r := range rules {
		p.Add(r)
	}
	return b, p
}

func TestPassThrough(t *testing.T) {
	b, p := setup(t)
	if r := do(t.Context(), http.MethodPut, p.URL()+"/bkt/a/b", "data"); r.status != http.StatusOK {
		t.Fatalf("PUT: %+v", r)
	}
	if r := do(t.Context(), http.MethodGet, p.URL()+"/bkt/a/b", ""); r.body != "data" {
		t.Errorf("GET body = %q, want data", r.body)
	}
	if r := do(t.Context(), http.MethodGet, p.URL()+"/bkt/missing", ""); r.status != http.StatusNotFound {
		t.Errorf("GET missing: status %d, want 404", r.status)
	}
	// SigV4 signs the Host header, so the store must see the client's.
	want := strings.TrimPrefix(p.URL(), "http://")
	for _, h := range b.hosts {
		if h != want {
			t.Errorf("backend saw Host %q, want %q", h, want)
		}
	}
}

func TestFail(t *testing.T) {
	b, p := setup(t, faultproxy.Rule{Fault: faultproxy.Fail(http.StatusServiceUnavailable, "SlowDown")})
	r := do(t.Context(), http.MethodPut, p.URL()+"/bkt/k", "v")
	if r.status != http.StatusServiceUnavailable || !strings.Contains(r.body, "<Code>SlowDown</Code>") {
		t.Errorf("got %d %q, want 503 with SlowDown", r.status, r.body)
	}
	if _, ok := b.stored(); ok {
		t.Error("Fail forwarded the write")
	}
}

func TestFailAfter(t *testing.T) {
	b, p := setup(t, faultproxy.Rule{Fault: faultproxy.FailAfter(http.StatusPreconditionFailed, "PreconditionFailed")})
	r := do(t.Context(), http.MethodPut, p.URL()+"/bkt/k", "v")
	if r.status != http.StatusPreconditionFailed || !strings.Contains(r.body, "<Code>PreconditionFailed</Code>") {
		t.Errorf("got %d %q, want 412", r.status, r.body)
	}
	if v, _ := b.stored(); v != "v" {
		t.Error("FailAfter didn't forward the write")
	}
}

func TestDropResponse(t *testing.T) {
	b, p := setup(t, faultproxy.Rule{Fault: faultproxy.DropResponse()})
	if r := do(t.Context(), http.MethodPut, p.URL()+"/bkt/k", "v"); r.err == nil {
		t.Errorf("got %+v, want a connection error", r)
	}
	if v, _ := b.stored(); v != "v" {
		t.Error("DropResponse didn't forward the write")
	}
	if log := p.Log(); len(log) != 1 || log[0].StoreStatus != http.StatusOK || log[0].ClientStatus != 0 {
		t.Errorf("log = %+v, want store 200 and client 0", log)
	}
}

func TestDelayReply(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// The client leaves once the proxy holds the reply, however long that takes.
	b, p := setup(t, faultproxy.Rule{Fault: faultproxy.DelayReply(time.Minute), Held: cancel})
	if r := do(ctx, http.MethodPut, p.URL()+"/bkt/k", "v"); r.err == nil {
		t.Errorf("got %+v, want a canceled request", r)
	}
	if v, _ := b.stored(); v != "v" {
		t.Error("DelayReply didn't forward the write")
	}
}

func TestDelay(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// The client leaves once the proxy holds the request, however long that takes.
	b, p := setup(t, faultproxy.Rule{Op: faultproxy.OpPut, Times: 1, Fault: faultproxy.Delay(time.Minute), Held: cancel})
	if r := do(ctx, http.MethodPut, p.URL()+"/bkt/k", "v"); r.err == nil {
		t.Errorf("got %+v, want a canceled request", r)
	}
	// The proxy logs the request once its handler has given up.
	deadline := time.Now().Add(5 * time.Second)
	for len(p.Log()) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if log := p.Log(); len(log) != 1 || log[0].StoreStatus != 0 {
		t.Errorf("log = %+v, want one request that wasn't forwarded", log)
	}
	if _, ok := b.stored(); ok {
		t.Error("Delay forwarded the write after the client left")
	}
}

// TestHeld checks that Held runs once per held request, before Delay forwards
// it and after DelayReply did.
func TestHeld(t *testing.T) {
	for name, c := range map[string]struct {
		fault  faultproxy.Fault
		stored bool
	}{
		"Delay":      {faultproxy.Delay(0), false},
		"DelayReply": {faultproxy.DelayReply(0), true},
	} {
		t.Run(name, func(t *testing.T) {
			var b *backend
			var held []bool
			b, p := setup(t, faultproxy.Rule{Skip: 1, Times: 1, Fault: c.fault, Held: func() {
				v, _ := b.stored()
				held = append(held, v == "2")
			}})
			for _, v := range []string{"1", "2", "3"} {
				if r := do(t.Context(), http.MethodPut, p.URL()+"/bkt/k", v); r.status != http.StatusOK {
					t.Fatalf("PUT %s: %+v", v, r)
				}
			}
			if len(held) != 1 || held[0] != c.stored {
				t.Errorf("Held saw the write stored %v, want once with %v", held, c.stored)
			}
		})
	}
}

// TestHeldClientLeft checks that a request whose client left while Held
// blocked, as a killed process does, gets no reply, and that Delay drops it.
func TestHeldClientLeft(t *testing.T) {
	for name, c := range map[string]struct {
		fault  faultproxy.Fault
		stored bool
	}{
		"Delay":      {faultproxy.Delay(0), false},
		"DelayReply": {faultproxy.DelayReply(0), true},
	} {
		t.Run(name, func(t *testing.T) {
			// With no delay left, a wrong choice shows up only some of the time.
			for range 10 {
				ctx, cancel := context.WithCancel(t.Context())
				b, p := setup(t, faultproxy.Rule{Fault: c.fault, Held: func() {
					cancel()

					// The proxy learns of the closed connection a little later.
					time.Sleep(50 * time.Millisecond)
				}})
				if r := do(ctx, http.MethodPut, p.URL()+"/bkt/k", "v"); r.err == nil {
					t.Fatalf("got %+v, want a canceled request", r)
				}
				for deadline := time.Now().Add(5 * time.Second); len(p.Log()) == 0 && time.Now().Before(deadline); {
					time.Sleep(10 * time.Millisecond)
				}
				if log := p.Log(); len(log) != 1 || log[0].ClientStatus != 0 || (log[0].StoreStatus != 0) != c.stored {
					t.Fatalf("log = %+v, want one request without a reply, forwarded %v", log, c.stored)
				}
				if _, ok := b.stored(); ok != c.stored {
					t.Fatalf("the store has the write: %v, want %v", ok, c.stored)
				}
			}
		})
	}
}

// TestLogTimesAndETag checks that the log holds the store's ETag even when the
// client got another reply, and the time a request took.
func TestLogTimesAndETag(t *testing.T) {
	const wait = 20 * time.Millisecond
	_, p := setup(t,
		faultproxy.Rule{Times: 1, Fault: faultproxy.FailAfter(http.StatusServiceUnavailable, "SlowDown")},
		faultproxy.Rule{Times: 1, Fault: faultproxy.DelayReply(wait)},
	)
	before := time.Now()
	do(t.Context(), http.MethodPut, p.URL()+"/bkt/k", "v")
	do(t.Context(), http.MethodPut, p.URL()+"/bkt/k", "v")
	log := p.Log()
	if len(log) != 2 {
		t.Fatalf("log = %+v, want 2 requests", log)
	}
	for _, e := range log {
		if e.ETag != `"v"` || e.Start.Before(before) || e.End.Before(e.Start) || e.End.After(time.Now()) {
			t.Errorf("logged %+v, want the store's ETag and times within the test", e)
		}
	}
	if d := log[1].End.Sub(log[1].Start); d < wait {
		t.Errorf("the held request took %v in the log, want at least %v", d, wait)
	}
}

func TestTruncateAndCorrupt(t *testing.T) {
	b, p := setup(t,
		faultproxy.Rule{Op: faultproxy.OpGet, Key: "t", Fault: faultproxy.Truncate(3)},
		faultproxy.Rule{Op: faultproxy.OpGet, Key: "c", Fault: faultproxy.Corrupt()},
	)
	b.objects["/bkt/t"] = "abcdef"
	b.objects["/bkt/c"] = "abcdef"
	b.objects["/bkt/l"] = "abcdef"
	// Truncate and Corrupt leave other operations alone even when the rule
	// matches them.
	p.Add(faultproxy.Rule{Fault: faultproxy.Corrupt(), Times: 1})
	if r := do(t.Context(), http.MethodGet, p.URL()+"/bkt?list-type=2&prefix=l", ""); r.body != "<ListBucketResult/>" {
		t.Errorf("Corrupt on a list: got %q, want it unchanged", r.body)
	}
	if r := do(t.Context(), http.MethodGet, p.URL()+"/bkt/l", ""); r.body == "abcdef" {
		t.Error("Corrupt rule was used up by the list")
	}
	if r := do(t.Context(), http.MethodGet, p.URL()+"/bkt/t", ""); r.err != nil || r.body != "abc" {
		t.Errorf("Truncate: got %+v, want a clean abc", r)
	}
	r := do(t.Context(), http.MethodGet, p.URL()+"/bkt/c", "")
	if r.err != nil || len(r.body) != 6 || r.body == "abcdef" {
		t.Errorf("Corrupt: got %+v, want 6 different bytes", r)
	}
}

func TestMatching(t *testing.T) {
	_, p := setup(t,
		faultproxy.Rule{
			Op: faultproxy.OpPut, Key: "repos/*/manifest", Cond: faultproxy.CondIfMatch,
			Skip: 1, Times: 1, Fault: faultproxy.Fail(http.StatusConflict, "A"),
		},
		faultproxy.Rule{Op: faultproxy.OpList, Key: "repos/", Fault: faultproxy.Fail(http.StatusTeapot, "B")},
	)
	put := func(path string, header ...string) int {
		return do(t.Context(), http.MethodPut, p.URL()+"/bkt/"+path, "v", header...).status
	}
	cases := []struct {
		name string
		got  int
		want int
	}{
		{"no If-Match", put("repos/x/manifest"), http.StatusOK},
		{"If-None-Match: *", put("repos/x/manifest", "If-None-Match", "*"), http.StatusOK},
		{"* doesn't cross /", put("repos/x/y/manifest", "If-Match", `"e"`), http.StatusOK},
		{"skipped", put("repos/x/manifest", "If-Match", `"e"`), http.StatusOK},
		{"fires", put("repos/x/manifest", "If-Match", `"e"`), http.StatusConflict},
		{"used up", put("repos/x/manifest", "If-Match", `"e"`), http.StatusOK},
		{"list by prefix", do(t.Context(), http.MethodGet, p.URL()+"/bkt?list-type=2&prefix=repos/", "").status, http.StatusTeapot},
		{"list other prefix", do(t.Context(), http.MethodGet, p.URL()+"/bkt?list-type=2&prefix=x/", "").status, http.StatusOK},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("%s: status %d, want %d", c.name, c.got, c.want)
		}
	}
	if log := p.Log(); len(log) != len(cases) || log[6].Op != faultproxy.OpList || log[6].Key != "repos/" || log[4].IfMatch != `"e"` {
		t.Errorf("log = %+v", log)
	}
}

// TestMatchingBody checks that a rule with Body fires only on that body, that
// other bodies don't use up its Skip, and that the store gets the whole body.
func TestMatchingBody(t *testing.T) {
	b, p := setup(t, faultproxy.Rule{
		Op: faultproxy.OpPut, Body: func(b []byte) bool { return string(b) == "root" },
		Skip: 1, Fault: faultproxy.Fail(http.StatusConflict, "A"),
	})
	for i, c := range []struct {
		body string
		want int
	}{
		{"root", http.StatusOK},
		{"leaf", http.StatusOK},
		{"root", http.StatusConflict},
	} {
		if r := do(t.Context(), http.MethodPut, p.URL()+"/bkt/k", c.body); r.status != c.want {
			t.Errorf("PUT %d of %s: %+v, want %d", i+1, c.body, r, c.want)
		}
	}
	if v, _ := b.stored(); v != "leaf" {
		t.Errorf("the store has %q, want leaf", v)
	}
}

// TestEmptyBody checks that an empty PUT reaches the store with Content-Length 0,
// because S3 stores refuse a chunked one.
func TestEmptyBody(t *testing.T) {
	for name, rules := range map[string][]faultproxy.Rule{
		"no rule": nil,
		"Body":    {{Op: faultproxy.OpPut, Body: func([]byte) bool { return true }, Fault: faultproxy.DelayReply(0)}},
		"Delay":   {{Fault: faultproxy.Delay(0)}},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.ContentLength != 0 {
					w.WriteHeader(http.StatusLengthRequired)
				}
			}))
			t.Cleanup(srv.Close)
			p := faultproxy.New(t, srv.URL, "bkt")
			for _, r := range rules {
				p.Add(r)
			}
			if r := do(t.Context(), http.MethodPut, p.URL()+"/bkt/k", ""); r.status != http.StatusOK {
				t.Errorf("got %+v, want 200", r)
			}
		})
	}
}

// TestBodyStreams checks that the store gets the start of a body before the
// client has sent the rest, unless a rule has to look at that body.
func TestBodyStreams(t *testing.T) {
	const limit = 16 << 10
	for name, c := range map[string]struct {
		path string
		size int64
	}{
		"other key":      {"/bkt/packs/p", 2},
		"over the limit": {"/bkt/review/n", limit + 1},
		"unknown length": {"/bkt/review/n", -1},
	} {
		t.Run(name, func(t *testing.T) {
			started := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				if _, err := io.ReadFull(r.Body, make([]byte, 1)); err == nil {
					close(started)
				}
				_, _ = io.Copy(io.Discard, r.Body)
			}))
			t.Cleanup(srv.Close)
			p := faultproxy.New(t, srv.URL, "bkt")
			p.Add(faultproxy.Rule{Op: faultproxy.OpPut, Key: "review/*", Body: func(b []byte) bool {
				t.Errorf("Body got %d bytes", len(b))
				return true
			}, Fault: faultproxy.Fail(http.StatusConflict, "A")})

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			pr, pw := io.Pipe()
			req, err := http.NewRequestWithContext(ctx, http.MethodPut, p.URL()+c.path, pr)
			if err != nil {
				t.Fatal(err)
			}
			req.ContentLength = c.size
			go func() {
				_, _ = pw.Write([]byte("x"))
				select {
				case <-started:
				case <-ctx.Done():
				}
				_, _ = pw.Write(make([]byte, max(c.size, 2)-1))
				_ = pw.Close()
			}()
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("the store didn't get the start of the body: %v", err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Errorf("status %d, want 200", resp.StatusCode)
			}
		})
	}
}

// TestBodyAtLimit checks that Body sees all of the largest review node.
func TestBodyAtLimit(t *testing.T) {
	const limit = 16 << 10
	_, p := setup(t, faultproxy.Rule{
		Op: faultproxy.OpPut, Body: func(b []byte) bool { return len(b) == limit },
		Fault: faultproxy.Fail(http.StatusConflict, "A"),
	})
	if r := do(t.Context(), http.MethodPut, p.URL()+"/bkt/k", strings.Repeat("x", limit)); r.status != http.StatusConflict {
		t.Errorf("got %+v, want 409", r)
	}
}

func TestAfterApplyNeedsSuccess(t *testing.T) {
	_, p := setup(t, faultproxy.Rule{Op: faultproxy.OpGet, Times: 1, Fault: faultproxy.FailAfter(http.StatusInternalServerError, "InternalError")})
	if r := do(t.Context(), http.MethodGet, p.URL()+"/bkt/missing", ""); r.status != http.StatusNotFound {
		t.Errorf("first GET: status %d, want the store's 404", r.status)
	}
	do(t.Context(), http.MethodPut, p.URL()+"/bkt/k", "v")
	if r := do(t.Context(), http.MethodGet, p.URL()+"/bkt/k", ""); r.status != http.StatusInternalServerError {
		t.Errorf("second GET: status %d, want 500, because the 404 didn't count as fired", r.status)
	}
}

func TestTimesUnderConcurrency(t *testing.T) {
	_, p := setup(t, faultproxy.Rule{Op: faultproxy.OpPut, Times: 1, Fault: faultproxy.FailAfter(http.StatusInternalServerError, "X")})
	var wg sync.WaitGroup
	var mu sync.Mutex
	failed := 0
	for range 16 {
		wg.Go(func() {
			if do(t.Context(), http.MethodPut, p.URL()+"/bkt/k", "v").status == http.StatusInternalServerError {
				mu.Lock()
				failed++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if failed != 1 {
		t.Errorf("rule fired %d times, want 1", failed)
	}
}

// recordingTB catches Fatalf, which a real test would stop on.
type recordingTB struct {
	testing.TB
	failed []string
}

func (r *recordingTB) Fatalf(format string, args ...any) {
	r.failed = append(r.failed, fmt.Sprintf(format, args...))
}

func TestAddRejectsRulesThatCantFire(t *testing.T) {
	_, url := newBackend(t)
	tb := &recordingTB{TB: t}
	p := faultproxy.New(tb, url, "bkt")
	p.Add(faultproxy.Rule{Key: "repos/[a", Fault: faultproxy.DropResponse()})
	p.Add(faultproxy.Rule{Fault: faultproxy.Truncate(-1)})
	p.Add(faultproxy.Rule{Op: faultproxy.OpPut, Fault: faultproxy.Corrupt()})
	p.Add(faultproxy.Rule{Key: "repos/*", Fault: faultproxy.Truncate(0)})
	p.Add(faultproxy.Rule{Op: faultproxy.OpGet, Fault: faultproxy.Corrupt()})
	p.Add(faultproxy.Rule{Fault: faultproxy.DropResponse(), Held: func() {}})
	p.Add(faultproxy.Rule{Body: func([]byte) bool { return true }, Fault: faultproxy.DropResponse()})
	if len(tb.failed) != 5 {
		t.Errorf("Add failed the test %d times, want 5: %q", len(tb.failed), tb.failed)
	}
}

func TestGetOnlyFaults(t *testing.T) {
	b, p := setup(t,
		// A Corrupt rule must not use up its Skip on a list or shadow a PUT rule.
		faultproxy.Rule{Key: "k", Skip: 1, Times: 1, Fault: faultproxy.Corrupt()},
		faultproxy.Rule{Op: faultproxy.OpPut, Key: "k", Times: 1, Fault: faultproxy.Fail(http.StatusTeapot, "X")},
	)
	b.objects["/bkt/k"] = "abcdef"
	do(t.Context(), http.MethodGet, p.URL()+"/bkt?list-type=2&prefix=k", "")
	if r := do(t.Context(), http.MethodPut, p.URL()+"/bkt/k", "x"); r.status != http.StatusTeapot {
		t.Errorf("PUT: status %d, want the PUT rule's 418", r.status)
	}
	if r := do(t.Context(), http.MethodGet, p.URL()+"/bkt/k", ""); r.body != "abcdef" {
		t.Errorf("first GET: got %q, want it skipped", r.body)
	}
	if r := do(t.Context(), http.MethodGet, p.URL()+"/bkt/k", ""); r.body == "abcdef" {
		t.Error("second GET wasn't corrupted")
	}
}
