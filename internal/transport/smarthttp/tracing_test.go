package smarthttp_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	collector "go.opentelemetry.io/proto/slim/otlp/collector/trace/v1"
	trace "go.opentelemetry.io/proto/slim/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/tracing"
	"github.com/KimNorgaard/margit/internal/tracingtest"
	"github.com/KimNorgaard/margit/internal/transport/smarthttp"
)

func (e *env) checkTrace(data []byte, name, result string, failed bool, want map[string]int) {
	t := e.t
	t.Helper()
	for _, secret := range []string{e.id, "widgets", "refs/heads/main", "core.hooksPath", "private-file", strings.Repeat("\x11", 16)} {
		if bytes.Contains(data, []byte(secret)) {
			t.Fatal("trace contains repository data, arguments, or client trace context")
		}
	}
	var msg collector.ExportTraceServiceRequest
	if err := proto.Unmarshal(data, &msg); err != nil {
		t.Fatal(err)
	}
	spans := msg.GetResourceSpans()[0].GetScopeSpans()[0].GetSpans()
	root := spans[0]
	if root.GetName() != name || (root.GetStatus().GetCode() == trace.Status_STATUS_CODE_ERROR) != failed || len(root.GetParentSpanId()) != 0 {
		t.Fatalf("got %v, want %s root with failed=%t", root, name, failed)
	}
	attrs := root.GetAttributes()
	if result == "" && len(attrs) != 0 || result != "" && (len(attrs) != 1 || attrs[0].GetKey() != "margit.result" || attrs[0].GetValue().GetStringValue() != result) {
		t.Fatalf("%s attributes %v, want result %q", name, attrs, result)
	}
	counts := map[string]int{}
	for _, s := range spans {
		if len(s.GetEvents()) != 0 || len(s.GetLinks()) != 0 || s.GetStatus().GetMessage() != "" {
			t.Fatalf("unexpected trace details on %s", s.GetName())
		}
		if s != root && (!bytes.Equal(s.GetParentSpanId(), root.GetSpanId()) || len(s.GetAttributes()) != 0) {
			t.Fatalf("unexpected child span %v", s)
		}
		counts[s.GetName()]++
	}
	for step, n := range want {
		if counts[step] != n {
			t.Errorf("%s has %d spans named %s, want %d", name, counts[step], step, n)
		}
	}
}

func TestTraceSteps(t *testing.T) {
	defer smarthttp.SetReadWait(10 * time.Millisecond)()
	rec, next := tracingtest.Collector(t)
	a := allow
	a.reads = make(chan struct{}, 1)
	a.tracing = rec
	e := newEnv(t, a)

	const refs = "/acme/widgets/info/refs?service=git-upload-pack"
	header := http.Header{"Traceparent": {"00-11111111111111111111111111111111-2222222222222222-01"}, "Baggage": {"x=private-file"}}
	for _, cold := range []bool{true, false} {
		if resp, _ := e.do(http.MethodGet, refs, header, nil); resp.StatusCode != http.StatusOK {
			t.Fatalf("advertisement = %d", resp.StatusCode)
		}
		want := map[string]int{"cache.wait": 1, "reconcile": 0, "queue.read_slot": 1, "git.upload-pack": 1}
		if cold {
			want["cache.wait"], want["reconcile"] = 3, 1
		}
		e.checkTrace(next(), "fetch.advertise", "", false, want)
	}
	a.reads <- struct{}{}
	if resp, _ := e.do(http.MethodGet, refs, nil, nil); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("read queue full = %d", resp.StatusCode)
	}
	e.checkTrace(next(), "fetch.advertise", "", true, map[string]int{"queue.read_slot": 1, "git.upload-pack": 0})

	commitFile(t, e.src, "private-file", []byte("x"))
	git(t, e.src, "push", "-q", e.url+"/acme/widgets", "main")
	e.checkTrace(next(), "push.advertise", "", false, map[string]int{"git.receive-pack": 1})
	e.checkTrace(next(), "push", "committed", false, map[string]int{
		"queue.push_turn": 1, "queue.push_slot": 1, "queue.read_slot": 0, "cache.wait": 1, "reconcile": 1,
		"git.receive-pack": 1, "git.cat-file": 1, "wal.publish": 1, "manifest.cas": 1,
	})
	<-a.reads

	if _, err := gitErr(t, e.src, "push", e.url+"/acme/widgets", "main:refs/foo"); err == nil {
		t.Fatal("a one-level ref was accepted")
	}
	e.checkTrace(next(), "push.advertise", "", false, nil)
	e.checkTrace(next(), "push", "denied", true, nil)

	// Neither a successful credential probe nor a push with the wrong media
	// type can appear before the next traced request.
	const push = "/acme/widgets/git-receive-pack"
	if resp, _ := e.do(http.MethodPost, push, http.Header{"Content-Type": {pushType}}, strings.NewReader("0000")); resp.StatusCode != 200 {
		t.Fatalf("probe = %d", resp.StatusCode)
	}
	if resp, _ := e.do(http.MethodPost, push, nil, strings.NewReader("0000")); resp.StatusCode != 415 {
		t.Fatalf("wrong content type = %d", resp.StatusCode)
	}
	if resp, _ := e.do(http.MethodPost, "/acme/widgets/git-upload-pack", nil, strings.NewReader(lsRefs)); resp.StatusCode != 415 {
		t.Fatalf("wrong content type = %d", resp.StatusCode)
	}
	e.checkTrace(next(), "fetch", "rejected", true, nil)
	if err := <-cloneAsync(t, e.url+"/acme/widgets"); err != nil {
		t.Fatal(err)
	}
	e.checkTrace(next(), "fetch.advertise", "", false, nil)
	e.checkTrace(next(), "ls_refs", "ok", false, map[string]int{"git.upload-pack": 1})
	e.checkTrace(next(), "fetch", "ok", false, map[string]int{"git.upload-pack": 1})
	if rec.Drops() != (tracing.DropCounts{}) {
		t.Fatalf("unexpected drops %+v", rec.Drops())
	}
}

// Fail one of the two advertisement writes or the flush that follows a
// transfer write. The client has already received the 200 in the latter case.
type failedReply struct {
	http.ResponseWriter
	failWrite int
}

func (w *failedReply) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *failedReply) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	w.failWrite--
	if w.failWrite == 0 {
		return n, errors.New("private-file write failed")
	}
	return n, err
}

func (w *failedReply) FlushError() error {
	if err := http.NewResponseController(w.ResponseWriter).Flush(); err != nil {
		return err
	}
	return errors.New("private-file flush failed")
}

func TestTraceWriteErrors(t *testing.T) {
	rec, next := tracingtest.Collector(t)
	a := allow
	a.tracing = rec
	a.wrap = func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fail := map[string]int{"git-upload-pack": 1, "git-receive-pack": 2}[r.URL.Query().Get("service")]
			h.ServeHTTP(&failedReply{w, fail}, r)
		})
	}
	e := newEnv(t, a)
	head := e.commit()
	for service, root := range map[string]string{"git-upload-pack": "fetch.advertise", "git-receive-pack": "push.advertise"} {
		e.do(http.MethodGet, "/acme/widgets/info/refs?service="+service, nil, nil)
		e.checkTrace(next(), root, "", true, nil)
	}
	// The push creates a branch at a commit the repository already has.
	line := strings.Repeat("0", 40) + " " + head + " refs/heads/copy\x00report-status"
	for _, tc := range []struct{ service, content, body, root, result string }{
		{"git-receive-pack", pushType, fmt.Sprintf("%04x%s0000%s", len(line)+4, line, emptyPack()), "push", "committed"},
		{"git-upload-pack", requestType, "0032want " + head + "\n00000009done\n", "fetch", "canceled"},
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, e.url+"/acme/widgets/"+tc.service, strings.NewReader(tc.body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", tc.content)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, err = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != 200 || err == nil {
			t.Fatalf("%s = %d, %v, want a broken stream after HTTP 200", tc.service, resp.StatusCode, err)
		}
		e.checkTrace(next(), tc.root, tc.result, true, nil)
	}
	if e.refs()["refs/heads/copy"] != head {
		t.Error("push wasn't committed")
	}
}
