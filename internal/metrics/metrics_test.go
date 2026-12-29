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
	g := r.Gauge("test_queue_entries", "Queue length.", "queue")
	r.GaugeFunc("test_size_bytes", "Size.", func() float64 { return 1.5e9 })

	c.Inc("b", "/x")
	c.Add(2, "a", `q"u\o`+"\nte")
	c.Add(0, "c", "")
	h.Observe(0.05, "get")
	h.Observe(0.1, "get")
	h.Observe(0.5, "get")
	h.Observe(3, "get")
	h.Observe(1, "put")
	plain.Inc()
	g.Set(3, "a")
	g.Set(7, "b")
	g.Set(5, "a")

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
# HELP test_queue_entries Queue length.
# TYPE test_queue_entries gauge
test_queue_entries{queue="a"} 5
test_queue_entries{queue="b"} 7
# HELP test_size_bytes Size.
# TYPE test_size_bytes gauge
test_size_bytes 1.5e+09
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
	if v, ok := g.Value("b"); v != 7 || !ok {
		t.Fatalf("gauge Value = %v, %v, want 7, true", v, ok)
	}

	// Reset removes every series of the gauge and nothing else.
	g.Reset()
	if _, ok := g.Value("a"); ok {
		t.Fatal("a series survived Reset")
	}
	b.Reset()
	if _, err := r.WriteTo(&b); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(b.String(), "test_queue_entries{") || !strings.Contains(b.String(), "test_plain_total 1") {
		t.Fatalf("output after Reset:\n%s", b.String())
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
	var g *metrics.Gauge
	c.Inc("x")
	h.Observe(1, "x")
	g.Set(1, "x")
	g.Add(1, "x")
	g.Reset()
	if h.Count("x") != 0 {
		t.Fatal("nil histogram has observations")
	}
	var q *metrics.Queue
	q.Wait()(metrics.Acquired)
	if c.Value("x") != 0 {
		t.Fatal("nil counter has a value")
	}
	if _, ok := g.Value("x"); ok {
		t.Fatal("nil gauge has a value")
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

func TestCounterFunc(t *testing.T) {
	r := metrics.NewRegistry()
	n := 1.5
	r.CounterFunc("test_wait_seconds_total", "Waits.", func() float64 { return n })
	for _, want := range []string{"1.5", "4"} {
		var b strings.Builder
		if _, err := r.WriteTo(&b); err != nil {
			t.Fatal(err)
		}
		if got := b.String(); got != "# HELP test_wait_seconds_total Waits.\n# TYPE test_wait_seconds_total counter\ntest_wait_seconds_total "+want+"\n" {
			t.Errorf("got %q, want the value %s", got, want)
		}
		n = 4
	}
}

// Both metrics of a scrape come from the same call.
func TestCollect(t *testing.T) {
	r := metrics.NewRegistry()
	n := 0.0
	r.Collect(func(r *metrics.Registry) {
		n++
		v := n
		r.GaugeFunc("test_open", "Open.", func() float64 { return v })
		r.CounterFunc("test_waits_total", "Waits.", func() float64 { return v })
	})
	for _, want := range []string{"1", "2"} {
		var b strings.Builder
		if _, err := r.WriteTo(&b); err != nil {
			t.Fatal(err)
		}
		if got := b.String(); got != "# HELP test_open Open.\n# TYPE test_open gauge\ntest_open "+want+
			"\n# HELP test_waits_total Waits.\n# TYPE test_waits_total counter\ntest_waits_total "+want+"\n" {
			t.Errorf("got %q, want the value %s twice", got, want)
		}
	}
}
