package smarthttp_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	stdmaps "maps"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/metrics"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/transport/smarthttp"
	"github.com/KimNorgaard/margit/internal/usecases/createrepo"
	"github.com/KimNorgaard/margit/internal/wal"
)

// recorded are the metrics of a handler that times its requests and their waits.
type recorded struct {
	push, fetch, wait   *metrics.Histogram
	depth               *metrics.Gauge
	turns, slots, reads *metrics.Queue
}

func newRecorded() recorded {
	reg := metrics.NewRegistry()
	r := recorded{
		push:  reg.Histogram("push", "Push.", metrics.DefBuckets, "result"),
		fetch: reg.Histogram("fetch", "Fetch.", metrics.DefBuckets, "request", "result"),
		wait:  reg.Histogram("wait", "Wait.", metrics.DefBuckets, "queue", "result"),
		depth: reg.Gauge("depth", "Depth.", "queue"),
	}
	r.turns, r.slots, r.reads = metrics.NewQueue("push_turn", r.wait, r.depth), metrics.NewQueue("push_slot", r.wait, r.depth), metrics.NewQueue("read_slot", r.wait, r.depth)
	return r
}

// pushes waits until the push results are exactly want. A client can get its answer
// before the handler returns.
func (r recorded) pushes(t *testing.T, want map[string]uint64) {
	t.Helper()
	got := map[string]uint64{}
	defer func() {
		if t.Failed() {
			t.Logf("push results %v, want %v", got, want)
		}
	}()
	waitFor(t, func() bool {
		clear(got)
		for _, res := range []string{"committed", "conflict", "denied", "busy", "unknown_outcome", "error", "rejected", "canceled"} {
			if n := r.push.Count(res); n > 0 {
				got[res] = n
			}
		}
		return stdmaps.Equal(got, want)
	})
}

// fetched waits until want fetch requests ended with result.
func (r recorded) fetched(t *testing.T, request, result string, want uint64) {
	t.Helper()
	defer func() {
		if t.Failed() {
			t.Logf("%d of %s ended as %s, want %d", r.fetch.Count(request, result), request, result, want)
		}
	}()
	waitFor(t, func() bool { return r.fetch.Count(request, result) == want })
}

// idle fails the test if anything still waits.
func (r recorded) idle(t *testing.T) {
	t.Helper()
	for _, q := range []string{"push_turn", "push_slot", "read_slot"} {
		if v, ok := r.depth.Value(q); !ok || v != 0 {
			t.Errorf("depth of %s = %v, %v, want 0", q, v, ok)
		}
	}
}

// Each push request is recorded once with what became of it.
func TestPushSeconds(t *testing.T) {
	defer smarthttp.SetReadIdle(200 * time.Millisecond)()
	a := allow
	a.recorded = newRecorded()
	e := newEnv(t, a)
	w := newWork(t, e.url+"/acme/widgets")
	commitFile(t, w, "a", []byte("a"))
	git(t, w, "push", "-q", "origin", "main")
	want := map[string]uint64{"committed": 1}
	a.recorded.pushes(t, want)

	if _, err := gitErr(t, w, "push", "origin", "main:refs/foo"); err == nil {
		t.Fatal("a one-level ref was accepted")
	}
	want["denied"] = 1
	a.recorded.pushes(t, want)

	e.s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/manifest", Times: 4, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
	commitFile(t, w, "b", []byte("b"))
	if _, err := gitErr(t, w, "push", "origin", "main"); err == nil {
		t.Fatal("a push with an unknown outcome succeeded")
	}
	want["unknown_outcome"] = 1
	a.recorded.pushes(t, want)

	e.s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/packs/*", Times: 1, Fault: fake.Fail(errors.New("boom"))})
	if _, err := gitErr(t, w, "push", "origin", "main"); err == nil {
		t.Fatal("a push whose pack upload failed succeeded")
	}
	want["error"] = 1
	a.recorded.pushes(t, want)

	// git's probe has no commands, and a request with another type isn't a push.
	header := http.Header{"Content-Type": {pushType}}
	if resp, body := e.do(http.MethodPost, "/acme/widgets/git-receive-pack", header, strings.NewReader("0000")); resp.StatusCode != http.StatusOK {
		t.Fatalf("probe = %d: %s", resp.StatusCode, body)
	}
	if resp, _ := e.do(http.MethodPost, "/acme/widgets/git-receive-pack", nil, strings.NewReader("0000")); resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("push without a type = %d, want 415", resp.StatusCode)
	}

	// The body stalls.
	if resp, _ := rawPush(t, e.url, "00"); resp.StatusCode != http.StatusRequestTimeout {
		t.Fatalf("stalled push = %d, want 408", resp.StatusCode)
	}
	want["canceled"] = 1
	a.recorded.pushes(t, want)
	a.recorded.idle(t)
}

// receive-pack refuses the only command before it calls the hook.
func TestPushSecondsRejected(t *testing.T) {
	a := allow
	a.recorded = newRecorded()
	e := newEnv(t, a)
	head := e.commit()
	const zero = "0000000000000000000000000000000000000000"
	line := fmt.Sprintf("%s %s refs/heads/new\x00report-status\n", zero, strings.Repeat("1", len(head)))
	body := fmt.Sprintf("%04x%s0000", len(line)+4, line)
	resp, out := e.do(http.MethodPost, "/acme/widgets/git-receive-pack", http.Header{"Content-Type": {pushType}}, strings.NewReader(body))
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(out), "ng refs/heads/new") && !strings.Contains(string(out), "unpack") {
		t.Fatalf("push without its pack = %d: %q", resp.StatusCode, out)
	}
	a.recorded.pushes(t, map[string]uint64{"rejected": 1})
}

// A push that waits is in the depth of its queue, and leaves it when it gets its turn or
// slot, when the wait runs out and when its client leaves.
func TestPushQueues(t *testing.T) {
	a := allow
	a.recorded = newRecorded()
	r := a.recorded
	e := newEnv(t, a)
	w := newWork(t, e.url+"/acme/widgets")
	depth := func(queue string, n float64) {
		t.Helper()
		waitFor(t, func() bool { v, _ := r.depth.Value(queue); return v == n })
	}
	finish := e.hold(nil)
	res := pushAsync(t, w)
	depth("push_turn", 1)

	// This client leaves while it waits. The first bytes of a body that never ends keep
	// the server from noticing, so it sends none.
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", strings.TrimPrefix(e.url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fmt.Fprintf(conn, "POST /acme/widgets/git-receive-pack HTTP/1.1\r\nHost: x\r\nContent-Type: %s\r\nContent-Length: 0\r\n\r\n", pushType)
	depth("push_turn", 2)
	_ = conn.Close()
	waitFor(t, func() bool { return r.wait.Count("push_turn", "canceled") == 1 })
	depth("push_turn", 1)

	finish()
	if err := <-res; err != nil {
		t.Fatal(err)
	}
	r.pushes(t, map[string]uint64{"committed": 1, "busy": 1})
	r.idle(t)

	defer smarthttp.SetPushWait(100 * time.Millisecond)()
	finish = e.hold(nil)
	if err := <-pushAsync(t, w); err == nil {
		t.Fatal("a push past the wait succeeded")
	}
	finish()
	r.idle(t)
	if n := r.wait.Count("push_turn", "timeout"); n != 1 {
		t.Errorf("%d turns timed out, want 1", n)
	}
	if n := r.wait.Count("push_slot", "acquired"); n != 3 {
		t.Errorf("%d slots acquired, want 3 for the two held pushes and the one that committed", n)
	}
}

// A push that has its repository's turn waits in the queue for a slot that a push to
// another repository holds, until its client leaves or the wait runs out.
func TestPushSlotQueue(t *testing.T) {
	a := allow
	a.recorded = newRecorded()
	r := a.recorded
	e := newEnv(t, a)
	if _, err := createrepo.Create(t.Context(), e.s, e.w, wal.Actor{}, "acme", "gadgets", nil); err != nil {
		t.Fatal(err)
	}
	e.hold(nil)
	const path = "/acme/gadgets/git-receive-pack"

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.url+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", pushType)
	go func() {
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}()
	waitFor(t, func() bool { v, _ := r.depth.Value("push_slot"); return v == 1 })
	cancel()
	r.pushes(t, map[string]uint64{"busy": 1})
	r.idle(t)

	defer smarthttp.SetPushWait(100 * time.Millisecond)()
	if resp, _ := e.do(http.MethodPost, path, http.Header{"Content-Type": {pushType}}, nil); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("push without a slot = %d, want 429", resp.StatusCode)
	}
	r.pushes(t, map[string]uint64{"busy": 2})
	r.idle(t)
	for _, tc := range []struct {
		queue, result string
		want          uint64
	}{{"push_turn", "acquired", 3}, {"push_slot", "acquired", 1}, {"push_slot", "canceled", 1}, {"push_slot", "timeout", 1}} {
		if n := r.wait.Count(tc.queue, tc.result); n != tc.want {
			t.Errorf("%d waits for %s ended as %s, want %d", n, tc.queue, tc.result, tc.want)
		}
	}
}

// Each upload-pack request is recorded once, and ls-refs apart from the rest.
func TestFetchSeconds(t *testing.T) {
	defer smarthttp.SetReadWait(100 * time.Millisecond)()
	reads := make(chan struct{}, 1)
	a := allow
	a.reads, a.recorded = reads, newRecorded()
	r := a.recorded
	e := newEnv(t, a)
	e.commit()
	if err := <-cloneAsync(t, e.url+"/acme/widgets"); err != nil {
		t.Fatal(err)
	}
	r.fetched(t, "ls_refs", "ok", 1)
	r.fetched(t, "fetch", "ok", 1)

	reads <- struct{}{}
	if resp, _ := e.do(http.MethodPost, "/acme/widgets/git-upload-pack", post(), strings.NewReader(lsRefs)); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("fetch without a slot = %d, want 429", resp.StatusCode)
	}
	<-reads
	r.fetched(t, "ls_refs", "busy", 1)
	if n := r.wait.Count("read_slot", "timeout"); n != 1 {
		t.Errorf("%d read slot waits timed out, want 1", n)
	}

	if resp, _ := e.do(http.MethodPost, "/acme/widgets/git-upload-pack", http.Header{"Content-Type": {requestType}, "Content-Encoding": {"br"}}, strings.NewReader("x")); resp.StatusCode < 400 {
		t.Fatalf("fetch with an unknown encoding = %d", resp.StatusCode)
	}
	r.fetched(t, "fetch", "rejected", 1)

	e.s.Add(fake.Rule{Op: fake.OpGet, Key: "repos/*/manifest", Times: 1, Skip: 1, Fault: fake.Fail(errors.New("boom"))})
	if resp, _ := e.do(http.MethodPost, "/acme/widgets/git-upload-pack", post(), strings.NewReader(lsRefs)); resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("fetch with a failing store = %d, want 500", resp.StatusCode)
	}
	r.fetched(t, "ls_refs", "error", 1)
	r.idle(t)
}

// A gzip body that its client cuts off is canceled, although a whole body with the same
// bytes is rejected.
func TestFetchSecondsCutBody(t *testing.T) {
	a := allow
	a.recorded = newRecorded()
	e := newEnv(t, a)
	conn := e.dial()
	_, _ = fmt.Fprintf(conn, "POST /acme/widgets/git-upload-pack HTTP/1.1\r\nHost: x\r\nContent-Type: %s\r\nContent-Encoding: gzip\r\nContent-Length: 1000\r\n\r\n%s", requestType, gzipped(t, []byte(lsRefs))[:20])
	_ = conn.Close()
	a.recorded.fetched(t, "fetch", "canceled", 1)
	a.recorded.fetched(t, "fetch", "rejected", 0)
}

// A fetch whose client leaves while it waits for a read slot is canceled.
func TestFetchSecondsCanceled(t *testing.T) {
	reads := make(chan struct{}, 1)
	a := allow
	a.reads, a.recorded = reads, newRecorded()
	r := a.recorded
	e := newEnv(t, a)
	e.commit()
	reads <- struct{}{}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.url+"/acme/widgets/git-upload-pack", strings.NewReader(lsRefs))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range post() {
		req.Header[k] = v
	}
	go func() {
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
	}()
	waitFor(t, func() bool { v, _ := r.depth.Value("read_slot"); return v == 1 })
	cancel()
	r.fetched(t, "ls_refs", "canceled", 1)
	if n := r.wait.Count("read_slot", "canceled"); n != 1 {
		t.Errorf("%d canceled waits, want 1", n)
	}
	r.idle(t)
}
