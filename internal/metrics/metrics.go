// Package metrics records counters, gauges and histograms and serves them in the
// Prometheus text format 0.0.4. See docs/adr/0032-health-endpoints-and-metrics.md.
//
// A nil *Counter, *Gauge or *Histogram records nothing, so code under test needs no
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

// scalar holds one value per series, for counters and gauges.
type scalar struct {
	f      family
	series map[string]float64
}

func (r *Registry) scalar(name, help, typ string, labels []string) *scalar {
	s := &scalar{f: family{name: name, help: help, typ: typ, labels: labels}, series: map[string]float64{}}
	r.add(s)
	return s
}

func (s *scalar) update(values []string, fn func(float64) float64) {
	k := s.f.key(values)
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	s.series[k] = fn(s.series[k])
}

func (s *scalar) value(values []string) float64 {
	k := s.f.key(values)
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	return s.series[k]
}

func (s *scalar) write(b *bytes.Buffer) {
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	s.f.header(b)
	for _, k := range sortedKeys(s.series) {
		s.f.sample(b, "", k, "", s.series[k])
	}
}

// Counter is a counter with fixed label names.
type Counter struct{ s *scalar }

// Counter creates a counter in r. The name ends in _total.
func (r *Registry) Counter(name, help string, labels ...string) *Counter {
	return &Counter{s: r.scalar(name, help, "counter", labels)}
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
	c.s.update(values, func(v float64) float64 { return v + delta })
}

// Inc adds 1 to the series with the label values.
func (c *Counter) Inc(values ...string) { c.Add(1, values...) }

// Value returns the series with the label values, or 0 if it doesn't exist.
func (c *Counter) Value(values ...string) float64 {
	if c == nil {
		return 0
	}
	return c.s.value(values)
}

// Gauge is a gauge with fixed label names.
type Gauge struct{ s *scalar }

// Gauge creates a gauge in r.
func (r *Registry) Gauge(name, help string, labels ...string) *Gauge {
	return &Gauge{s: r.scalar(name, help, "gauge", labels)}
}

// Set sets the series with the label values to v.
func (g *Gauge) Set(v float64, values ...string) {
	if g == nil {
		return
	}
	g.s.update(values, func(float64) float64 { return v })
}

// Add adds delta, which may be negative, to the series with the label values.
func (g *Gauge) Add(delta float64, values ...string) {
	if g == nil {
		return
	}
	g.s.update(values, func(v float64) float64 { return v + delta })
}

// Reset removes every series.
func (g *Gauge) Reset() {
	if g == nil {
		return
	}
	g.s.f.mu.Lock()
	defer g.s.f.mu.Unlock()
	clear(g.s.series)
}

// Value returns the series with the label values, and whether it exists.
func (g *Gauge) Value(values ...string) (float64, bool) {
	if g == nil {
		return 0, false
	}
	k := g.s.f.key(values)
	g.s.f.mu.Lock()
	defer g.s.f.mu.Unlock()
	v, ok := g.s.series[k]
	return v, ok
}

// valueFunc is a metric without labels that is read at scrape time.
type valueFunc struct {
	f  family
	fn func() float64
}

// GaugeFunc creates a gauge in r whose value fn returns at each scrape. fn
// runs during the scrape, so it must be fast and must not block.
func (r *Registry) GaugeFunc(name, help string, fn func() float64) {
	r.add(&valueFunc{f: family{name: name, help: help, typ: "gauge"}, fn: fn})
}

// CounterFunc is GaugeFunc for a counter, whose value must never decrease. The
// name ends in _total.
func (r *Registry) CounterFunc(name, help string, fn func() float64) {
	r.add(&valueFunc{f: family{name: name, help: help, typ: "counter"}, fn: fn})
}

func (v *valueFunc) write(b *bytes.Buffer) {
	v.f.header(b)
	v.f.sample(b, "", "", "", v.fn())
}

type collector func(*Registry)

// Collect calls fn at each scrape with an empty registry and writes the metrics that
// fn creates there, so that they can share one snapshot. fn must be fast and must not
// block.
func (r *Registry) Collect(fn func(*Registry)) { r.add(collector(fn)) }

func (c collector) write(b *bytes.Buffer) {
	r := NewRegistry()
	c(r)
	for _, m := range r.metrics {
		m.write(b)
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

// Count returns the number of observations with the label values, 0 if there are none.
func (h *Histogram) Count(values ...string) uint64 {
	if h == nil {
		return 0
	}
	k := h.f.key(values)
	h.f.mu.Lock()
	defer h.f.mu.Unlock()
	if s := h.series[k]; s != nil {
		return s.count
	}
	return 0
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
