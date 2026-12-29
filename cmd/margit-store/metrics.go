package main

import (
	"context"
	"io"
	"iter"

	"github.com/KimNorgaard/margit/internal/metrics"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/transport/smarthttp"
)

// workBuckets span a cached read of a few milliseconds and a push of several minutes.
var workBuckets = []float64{.005, .025, .1, .25, .5, 1, 2.5, 5, 10, 30, 60, 300}

// serveMetrics are the metrics that serve shares between packages.
// docs/spec/12-operations.md describes them.
type serveMetrics struct {
	push, fetch, git, publish, decisions *metrics.Histogram
	pushTurns, pushSlots, reads          *metrics.Queue
	pushes, retries, cas, storeOps       *metrics.Counter
}

func newServeMetrics(reg *metrics.Registry) serveMetrics {
	wait := reg.Histogram("margit_queue_wait_seconds", "Time requests waited for a push turn, a push slot or a read slot, by how the wait ended.", workBuckets, "queue", "result")
	depth := reg.Gauge("margit_queue_depth", "Requests waiting for a push turn, a push slot or a read slot.", "queue")
	return serveMetrics{
		push:      reg.Histogram("margit_push_duration_seconds", "Duration of push requests, the transfer from and to the client included, by result.", workBuckets, "result"),
		fetch:     reg.Histogram("margit_fetch_duration_seconds", "Duration of upload-pack requests, the transfer from and to the client included, by request and result.", workBuckets, "request", "result"),
		git:       reg.Histogram("margit_git_process_duration_seconds", "Run time of git processes, by git command.", workBuckets, "command"),
		publish:   reg.Histogram("margit_wal_publish_duration_seconds", "Time from the first upload of a WAL commit until its outcome is known or given up on, by result.", workBuckets, "result"),
		decisions: reg.Histogram("margit_review_request_duration_seconds", "Duration of approvals, withdrawals, merges and merge cancellations, by operation and result.", workBuckets, "operation", "result"),
		pushTurns: metrics.NewQueue("push_turn", wait, depth),
		pushSlots: metrics.NewQueue("push_slot", wait, depth),
		reads:     metrics.NewQueue("read_slot", wait, depth),
		pushes:    reg.Counter("margit_pushes_total", "Pushes that reached the commit or were refused a slot, by result.", "result"),
		retries:   reg.Counter("margit_push_retries_total", "Push commits checked again on a newer manifest after another write won the manifest CAS."),
		cas:       reg.Counter("margit_manifest_cas_attempts_total", "Conditional writes of a manifest, by operation and by the store's answer.", "operation", "result"),
		storeOps:  reg.Counter("margit_store_operations_total", "Calls to the object store, by operation and the work that made them. HTTP retries and pages of a listing aren't counted.", "operation", "workload"),
	}
}

// gitHTTP returns c with the metrics of pushes and fetches.
func (m serveMetrics) gitHTTP(c smarthttp.Config) smarthttp.Config {
	c.Pushes, c.Retries, c.PushSeconds, c.FetchSeconds = m.pushes, m.retries, m.push, m.fetch
	c.PushTurns, c.PushSlots, c.ReadQueue = m.pushTurns, m.pushSlots, m.reads
	return c
}

// countingStore counts each call to store in ops, by operation and workload.
type countingStore struct {
	store
	ops *metrics.Counter
}

// newCountingStore returns s with its calls counted in ops, where every series starts
// at 0.
func newCountingStore(s store, ops *metrics.Counter) countingStore {
	for _, op := range []string{"get", "put", "list", "delete"} {
		for _, w := range []metrics.Workload{
			metrics.WorkloadPush, metrics.WorkloadFetch, metrics.WorkloadCheckReport,
			metrics.WorkloadWebhooks, metrics.WorkloadMaintenance, metrics.WorkloadOther,
		} {
			ops.Add(0, op, string(w))
		}
	}
	return countingStore{s, ops}
}

func (s countingStore) count(ctx context.Context, op string) {
	s.ops.Inc(op, string(metrics.WorkloadOf(ctx)))
}

func (s countingStore) Get(ctx context.Context, key string, ifNoneMatch objectstore.Version) (*objectstore.Object, error) {
	s.count(ctx, "get")
	return s.store.Get(ctx, key, ifNoneMatch)
}

func (s countingStore) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	s.count(ctx, "put")
	return s.store.Put(ctx, key, body, size, cond)
}

func (s countingStore) List(ctx context.Context, prefix, delimiter string) iter.Seq2[objectstore.Entry, error] {
	s.count(ctx, "list")
	return s.store.List(ctx, prefix, delimiter)
}

func (s countingStore) ListAfter(ctx context.Context, prefix, after string) iter.Seq2[objectstore.Entry, error] {
	s.count(ctx, "list")
	return s.store.ListAfter(ctx, prefix, after)
}

func (s countingStore) Delete(ctx context.Context, key string) error {
	s.count(ctx, "delete")
	return s.store.Delete(ctx, key)
}
