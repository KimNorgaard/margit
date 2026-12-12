// Package metrics records counters and histograms and serves them in the
// Prometheus text format 0.0.4. See docs/adr/0032-health-endpoints-and-metrics.md.
//
// A nil *Counter or *Histogram records nothing, so code under test needs no
// registry.
package metrics

import (
	"bytes"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// ContentType is the Content-Type of the text format 0.0.4.
const ContentType = "text/plain; version=0.0.4; charset=utf-8"

// Registry holds metrics in the order they were created.
type Registry struct {
	mu      sync.Mutex
	metrics []writer
}

type writer interface {
	write(b *bytes.Buffer)
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry { return &Registry{} }

func (r *Registry) add(m writer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.metrics = append(r.metrics, m)
}

// WriteTo writes every metric in the text format. It renders the output in
// memory first, so a slow reader never holds a metric's lock and blocks the
// code that records it.
func (r *Registry) WriteTo(w io.Writer) (int64, error) {
	r.mu.Lock()
	ms := slices.Clone(r.metrics)
	r.mu.Unlock()
	var b bytes.Buffer
	for _, m := range ms {
		m.write(&b)
	}
	return b.WriteTo(w)
}

// ServeHTTP writes every metric with the text format's Content-Type.
func (r *Registry) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", ContentType)
	_, _ = r.WriteTo(w)
}

// family is the name, help and label names that every series of a metric
// shares, and the lock over its series.
type family struct {
	name, help, typ string
	labels          []string
	mu              sync.Mutex
}

// key joins label values into a map key. 0xff never occurs in UTF-8.
func (f *family) key(values []string) string {
	if len(values) != len(f.labels) {
		panic(fmt.Sprintf("metrics: %s takes %d label values, got %d", f.name, len(f.labels), len(values)))
	}
	return strings.Join(values, "\xff")
}

func (f *family) header(b *bytes.Buffer) {
	_, _ = fmt.Fprintf(b, "# HELP %s %s\n# TYPE %s %s\n", f.name, escape(f.help, false), f.name, f.typ)
}

// sample writes one line. extra is a label pair that follows the family's
// labels, such as le for a histogram bucket.
func (f *family) sample(b *bytes.Buffer, suffix, key, extra string, v float64) {
	b.WriteString(f.name + suffix)
	var pairs []string
	if len(f.labels) > 0 {
		for i, val := range strings.Split(key, "\xff") {
			pairs = append(pairs, f.labels[i]+`="`+escape(val, true)+`"`)
		}
	}
	if extra != "" {
		pairs = append(pairs, extra)
	}
	if len(pairs) > 0 {
		b.WriteString("{" + strings.Join(pairs, ",") + "}")
	}
	b.WriteString(" " + format(v) + "\n")
}

func escape(s string, quote bool) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, "\n", `\n`)
	if quote {
		s = strings.ReplaceAll(s, `"`, `\"`)
	}
	return s
}

func format(v float64) string {
	if math.IsInf(v, 1) {
		return "+Inf"
	}
	return strconv.FormatFloat(v, 'g', -1, 64)
}

// Counter is a counter with fixed label names.
type Counter struct {
	f      family
	series map[string]float64
}

// Counter creates a counter in r. The name ends in _total.
func (r *Registry) Counter(name, help string, labels ...string) *Counter {
	c := &Counter{f: family{name: name, help: help, typ: "counter", labels: labels}, series: map[string]float64{}}
	r.add(c)
	return c
}

// Add adds delta, which must not be negative, to the series with the label
// values. Adding 0 makes a series appear before its first event.
func (c *Counter) Add(delta float64, values ...string) {
	if c == nil {
		return
	}
	if delta < 0 {
		panic("metrics: negative counter delta")
	}
	k := c.f.key(values)
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	c.series[k] += delta
}

// Inc adds 1 to the series with the label values.
func (c *Counter) Inc(values ...string) { c.Add(1, values...) }

// Value returns the series with the label values, or 0 if it doesn't exist.
func (c *Counter) Value(values ...string) float64 {
	if c == nil {
		return 0
	}
	k := c.f.key(values)
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	return c.series[k]
}

func (c *Counter) write(b *bytes.Buffer) {
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	c.f.header(b)
	for _, k := range sortedKeys(c.series) {
		c.f.sample(b, "", k, "", c.series[k])
	}
}

// Histogram counts observations in buckets with fixed upper bounds.
type Histogram struct {
	f       family
	buckets []float64
	series  map[string]*histSeries
}

type histSeries struct {
	counts []uint64 // per bucket, not cumulative
	sum    float64
	count  uint64
}

// DefBuckets are Prometheus' default buckets, 5 ms to 10 s.
var DefBuckets = []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10}

// Histogram creates a histogram in r. buckets are the upper bounds in
// increasing order, without +Inf.
func (r *Registry) Histogram(name, help string, buckets []float64, labels ...string) *Histogram {
	if !slices.IsSorted(buckets) {
		panic("metrics: " + name + " buckets aren't sorted")
	}
	h := &Histogram{
		f:       family{name: name, help: help, typ: "histogram", labels: labels},
		buckets: slices.Clone(buckets),
		series:  map[string]*histSeries{},
	}
	r.add(h)
	return h
}

// Observe records v in the series with the label values.
func (h *Histogram) Observe(v float64, values ...string) {
	if h == nil {
		return
	}
	k := h.f.key(values)
	h.f.mu.Lock()
	defer h.f.mu.Unlock()
	s := h.series[k]
	if s == nil {
		s = &histSeries{counts: make([]uint64, len(h.buckets))}
		h.series[k] = s
	}
	if i, _ := slices.BinarySearch(h.buckets, v); i < len(h.buckets) {
		s.counts[i]++
	}
	s.sum += v
	s.count++
}

func (h *Histogram) write(b *bytes.Buffer) {
	h.f.mu.Lock()
	defer h.f.mu.Unlock()
	h.f.header(b)
	for _, k := range sortedKeys(h.series) {
		s := h.series[k]
		var cum uint64
		for i, le := range h.buckets {
			cum += s.counts[i]
			h.f.sample(b, "_bucket", k, `le="`+format(le)+`"`, float64(cum))
		}
		h.f.sample(b, "_bucket", k, `le="+Inf"`, float64(s.count))
		h.f.sample(b, "_sum", k, "", s.sum)
		h.f.sample(b, "_count", k, "", float64(s.count))
	}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
