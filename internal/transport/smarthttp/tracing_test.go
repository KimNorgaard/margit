package smarthttp_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/tracing"
	"github.com/KimNorgaard/margit/internal/tracingtest"
	"github.com/KimNorgaard/margit/internal/transport/smarthttp"
)

func TestTraceSteps(t *testing.T) {
	defer smarthttp.SetReadWait(10 * time.Millisecond)()
	rec, nextTrace := tracingtest.Collector(t)
	a := allow
	a.reads = make(chan struct{}, 1)
	// Supply only the roots under test, independently of server configuration.
	a.wrap = func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var tr tracing.Trace
			switch {
			case r.URL.Query().Get("service") == "git-upload-pack":
				tr = rec.Start("fetch.advertise")
				defer tr.End("", false)
			case r.Method == http.MethodPost:
				tr = rec.Start("push")
				defer tr.End("committed", false)
			}
			next.ServeHTTP(w, r.WithContext(tracing.WithTrace(r.Context(), tr)))
		})
	}
	e := newEnv(t, a)
	check := func(want map[string]int) {
		t.Helper()
		b := string(nextTrace())
		for name, n := range want {
			if count := strings.Count(b, name); count != n {
				t.Errorf("got %d spans named %s, want %d", count, name, n)
			}
		}
		for _, secret := range []string{e.id, "widgets", "refs/heads/main", "core.hooksPath", "private-file"} {
			if strings.Contains(b, secret) {
				t.Error("trace contains repository data or git arguments")
			}
		}
	}

	const refs = "/acme/widgets/info/refs?service=git-upload-pack"
	for _, cold := range []bool{true, false} {
		if resp, _ := e.do(http.MethodGet, refs, nil, nil); resp.StatusCode != http.StatusOK {
			t.Fatalf("advertisement = %d", resp.StatusCode)
		}
		want := map[string]int{"cache.wait": 1, "reconcile": 0, "queue.read_slot": 1, "git.upload-pack": 1}
		if cold {
			want["cache.wait"], want["reconcile"] = 3, 1
		}
		check(want)
	}
	a.reads <- struct{}{}
	if resp, _ := e.do(http.MethodGet, refs, nil, nil); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("read queue full = %d", resp.StatusCode)
	}
	check(map[string]int{"queue.read_slot": 1, "git.upload-pack": 0})

	commitFile(t, e.src, "private-file", []byte("x"))
	git(t, e.src, "push", "-q", e.url+"/acme/widgets", "main")
	check(map[string]int{
		"queue.push_turn": 1, "queue.push_slot": 1, "queue.read_slot": 0, "cache.wait": 1, "reconcile": 1,
		"git.receive-pack": 1, "git.cat-file": 1,
	})
	if rec.Drops() != (tracing.DropCounts{}) {
		t.Fatalf("unexpected drops %+v", rec.Drops())
	}
}
