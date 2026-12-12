package metrics_test

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/metrics"
)

func TestWrite(t *testing.T) {
	r := metrics.NewRegistry()
	c := r.Counter("test_events_total", "Events.\nSecond line with a \\.", "kind", "path")
	h := r.Histogram("test_duration_seconds", "Durations.", []float64{0.1, 1}, "op")
	plain := r.Counter("test_plain_total", "No labels.")
	r.Counter("test_unused_total", "Never incremented.", "kind")

	c.Inc("b", "/x")
	c.Add(2, "a", `q"u\o`+"\nte")
	c.Add(0, "c", "")
	h.Observe(0.05, "get")
	h.Observe(0.1, "get")
	h.Observe(0.5, "get")
	h.Observe(3, "get")
	h.Observe(1, "put")
	plain.Inc()

	want := `# HELP test_events_total Events.\nSecond line with a \\.
# TYPE test_events_total counter
test_events_total{kind="a",path="q\"u\\o\nte"} 2
test_events_total{kind="b",path="/x"} 1
test_events_total{kind="c",path=""} 0
# HELP test_duration_seconds Durations.
# TYPE test_duration_seconds histogram
test_duration_seconds_bucket{op="get",le="0.1"} 2
test_duration_seconds_bucket{op="get",le="1"} 3
test_duration_seconds_bucket{op="get",le="+Inf"} 4
test_duration_seconds_sum{op="get"} 3.65
test_duration_seconds_count{op="get"} 4
test_duration_seconds_bucket{op="put",le="0.1"} 0
test_duration_seconds_bucket{op="put",le="1"} 1
test_duration_seconds_bucket{op="put",le="+Inf"} 1
test_duration_seconds_sum{op="put"} 1
test_duration_seconds_count{op="put"} 1
# HELP test_plain_total No labels.
# TYPE test_plain_total counter
test_plain_total 1
# HELP test_unused_total Never incremented.
# TYPE test_unused_total counter
`
	var b strings.Builder
	n, err := r.WriteTo(&b)
	if err != nil {
		t.Fatal(err)
	}
	if b.String() != want {
		t.Fatalf("output:\n%s\nwant:\n%s", b.String(), want)
	}
	if n != int64(len(want)) {
		t.Fatalf("WriteTo = %d, want %d", n, len(want))
	}
	if got := c.Value("a", `q"u\o`+"\nte"); got != 2 {
		t.Fatalf("Value = %v, want 2", got)
	}
	if got := c.Value("z", ""); got != 0 {
		t.Fatalf("Value of a missing series = %v, want 0", got)
	}
}

func TestServeHTTP(t *testing.T) {
	r := metrics.NewRegistry()
	r.Counter("test_total", "Test.").Inc()
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
	if ct := rec.Header().Get("Content-Type"); ct != metrics.ContentType {
		t.Fatalf("Content-Type = %q", ct)
	}
	if !strings.Contains(rec.Body.String(), "\ntest_total 1\n") {
		t.Fatalf("body %q", rec.Body.String())
	}
}

func TestNil(t *testing.T) {
	var c *metrics.Counter
	var h *metrics.Histogram
	c.Inc("x")
	h.Observe(1, "x")
	if c.Value("x") != 0 {
		t.Fatal("nil counter has a value")
	}
}

func TestPanics(t *testing.T) {
	r := metrics.NewRegistry()
	c := r.Counter("test_total", "Test.", "a")
	for name, f := range map[string]func(){
		"label count":      func() { c.Inc() },
		"negative delta":   func() { c.Add(-1, "x") },
		"unsorted buckets": func() { r.Histogram("test_seconds", "Test.", []float64{1, 0.5}) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: no panic", name)
				}
			}()
			f()
		}()
	}
}

// blockingWriter reports its first Write on entered and blocks every Write
// until release is closed.
type blockingWriter struct {
	entered chan struct{}
	once    *sync.Once
	release chan struct{}
}

func (b blockingWriter) Write(p []byte) (int, error) {
	b.once.Do(func() { close(b.entered) })
	<-b.release
	return len(p), nil
}

// A reader that stops reading doesn't block recording.
func TestWriteToSlowReader(t *testing.T) {
	r := metrics.NewRegistry()
	c := r.Counter("test_total", "Test.", "a")
	h := r.Histogram("test_seconds", "Test.", metrics.DefBuckets, "a")
	for i := range 2000 {
		c.Inc(strconv.Itoa(i))
		h.Observe(1, strconv.Itoa(i))
	}
	w := blockingWriter{entered: make(chan struct{}), once: &sync.Once{}, release: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		_, _ = r.WriteTo(w)
		close(done)
	}()
	<-w.entered
	recorded := make(chan struct{})
	go func() {
		for range 100 {
			c.Inc("x")
			h.Observe(1, "x")
		}
		close(recorded)
	}()
	select {
	case <-recorded:
	case <-time.After(5 * time.Second):
		t.Fatal("recording blocked behind a slow reader")
	}
	close(w.release)
	<-done
}
