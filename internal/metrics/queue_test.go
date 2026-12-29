package metrics_test

import (
	"testing"

	"github.com/KimNorgaard/margit/internal/metrics"
)

func TestQueue(t *testing.T) {
	r := metrics.NewRegistry()
	wait := r.Histogram("test_wait_seconds", "Waits.", metrics.DefBuckets, "queue", "result")
	depth := r.Gauge("test_depth", "Depth.", "queue")
	want := func(queue string, n float64) {
		t.Helper()
		if v, ok := depth.Value(queue); !ok || v != n {
			t.Fatalf("depth of %s = %v, %v, want %v", queue, v, ok, n)
		}
	}
	a, b := metrics.NewQueue("a", wait, depth), metrics.NewQueue("b", wait, depth)
	want("a", 0)

	results := []metrics.WaitResult{metrics.Acquired, metrics.TimedOut, metrics.Canceled}
	done := make([]func(metrics.WaitResult), len(results))
	for i := range done {
		done[i] = a.Wait()
	}
	leaveB := b.Wait()
	want("a", 3)
	want("b", 1)
	for i, res := range results {
		done[i](res)
		want("a", float64(2-i))
		if n := wait.Count("a", string(res)); n != 1 {
			t.Errorf("%d waits of a ended as %s, want 1", n, res)
		}
	}
	leaveB(metrics.Acquired)
	want("b", 0)
	if n := wait.Count("b", string(metrics.TimedOut)); n != 0 {
		t.Errorf("%d timeouts of b, want 0", n)
	}
}

func TestWorkload(t *testing.T) {
	if w := metrics.WorkloadOf(t.Context()); w != metrics.WorkloadOther {
		t.Errorf("workload without a value = %s, want other", w)
	}
	ctx := metrics.WithWorkload(t.Context(), metrics.WorkloadMaintenance)
	if w := metrics.WorkloadOf(ctx); w != metrics.WorkloadMaintenance {
		t.Errorf("workload = %s, want maintenance", w)
	}
}
