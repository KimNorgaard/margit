package tracing

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func recorder(t *testing.T) *Recorder {
	t.Helper()
	r, err := newRecorder(100)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Stop() })
	return r
}

func next(t *testing.T, r *Recorder) *recording {
	t.Helper()
	select {
	case d := <-r.queue:
		if d == nil {
			t.Fatal("closed and empty queue")
		}
		return d
	default:
		t.Fatal("empty queue")
		return nil
	}
}

func TestDisabled(t *testing.T) {
	var r *Recorder
	tr := r.Start(push)
	tr.Rename(listRefs)
	tr.Step("cache.wait").End()
	tr.CommitRequest().End()
	tr.End("committed", false)
	_ = r.Stop()
	if tr.request != nil {
		t.Fatal("recording when disabled")
	}
	for _, percent := range []int{-1, 0, 101} {
		if _, err := newRecorder(percent); err == nil {
			t.Errorf("accepted %d percent", percent)
		}
	}
	if _, err := newRecorder(1); err != nil {
		t.Fatal(err)
	}
	if sample(0) {
		t.Fatal("sampled at zero percent")
	}
}

func TestTraceContext(t *testing.T) {
	ctx := t.Context()
	if WithTrace(ctx, Trace{}) != ctx || WithCommitRequests(ctx) != ctx || FromContext(ctx) != (Trace{}) {
		t.Fatal("an unsampled request changed the context")
	}
	r := recorder(t)
	tr := r.Start(push)
	child, cancel := context.WithCancel(WithTrace(ctx, tr))
	cancel()
	FromContext(child).Step("cache.wait").End()
	tr.End("canceled", true)
	if d := next(t, r); d.n != 1 || d.children[0].name != "cache.wait" {
		t.Fatal("lost the step when the request was canceled")
	}
}

func TestAllowedNames(t *testing.T) {
	const private = "private/repo?token=secret"
	r := recorder(t)
	for _, name := range []string{private, "withdrawal", "merge_cancellation"} {
		if r.Start(name).request != nil {
			t.Errorf("accepted root %q", name)
		}
	}
	for _, tc := range []struct {
		root, rename, result, wantRoot, wantResult, step string
	}{
		{push, private, "committed", push, "committed", "git.receive-pack"},
		{fetch, listRefs, "ok", listRefs, "ok", "git.upload-pack"},
		{fetch, forgeMerge, "replayed", fetch, resultError, "queue.read_slot"},
		{approval, "", "replayed", approval, "replayed", "wal.publish"},
		{merge, "", private, merge, resultError, "manifest.cas"},
		{"push.advertise", push, "committed", "push.advertise", "", "cache.wait"},
		{"fetch.advertise", listRefs, "rejected", "fetch.advertise", "", "reconcile"},
		{forgeRequest, forgeMerge, "committed", forgeMerge, "", "postgres.transaction"},
		{forgeRequest, private, private, forgeRequest, "", "storage.call"},
	} {
		tr := r.Start(tc.root)
		tr.Rename(tc.rename)
		tr.Step(private).End()
		tr.Step("git." + private).End()
		tr.Step("queue." + private).End()
		if tc.root == forgeRequest {
			tr.Step("cache.wait").End()
		} else {
			tr.Step("storage.call").End()
		}
		if tc.wantResult == "" {
			tr.Step("wal.publish").End()
			tr.Step("manifest.cas").End()
			tr.CommitRequest().End()
		}
		tr.Step(tc.step).End()
		tr.End(tc.result, true)
		d := next(t, r)
		if d.root.name != tc.wantRoot || d.result != tc.wantResult || !d.failed || d.n != 1 || d.children[0].name != tc.step {
			t.Errorf("%s became %s, result %q, failed %t, %d children, first %q", tc.root, d.root.name, d.result, d.failed, d.n, d.children[0].name)
		}
	}
}

func TestReservedSlots(t *testing.T) {
	r := recorder(t)
	tr := r.Start(merge)
	for range 18 {
		tr.Step("cache.wait").End()
	}
	for range 100 {
		tr.Step("git.merge-base").End()
	}
	for range 500 {
		tr.Step("store.request").End()
	}
	ctx := WithTrace(t.Context(), tr)
	late := FromContext(WithCommitRequests(ctx))
	for range 6 {
		pub := tr.Step("wal.publish")
		late.Step("store.request").End()
		write := tr.Step("manifest.cas")
		for range 3 {
			late.Step("store.request").End()
		}
		write.End()
		pub.End()
	}
	tr.Step("wal.publish").End()
	tr.Step("manifest.cas").End()
	late.Step("store.request").End()
	tr.End("committed", false)
	d := next(t, r)
	if d.n != 127 || r.Drops().SpanLimit != 75+452+3 {
		t.Fatalf("got %d children, drops %+v", d.n, r.Drops())
	}
	seen := map[[8]byte]bool{d.root.id: true}
	if d.id == [16]byte{} || d.root.id == [8]byte{} {
		t.Fatal("zero trace or root ID")
	}
	for i, s := range d.children {
		if s.id == [8]byte{} || seen[s.id] || s.start.Before(d.root.start) || s.end.Before(s.start) || s.end.After(d.root.end) {
			t.Fatalf("invalid ID or interval at %d", i)
		}
		seen[s.id] = true
	}
	for i := 91; i < 127; i += 6 {
		pub, write := d.children[i], d.children[i+2]
		if pub.name != "wal.publish" || write.name != "manifest.cas" || write.end.After(pub.end) || d.children[i+5].name != "store.request" {
			t.Fatalf("lost publication, CAS or store request at %d", i)
		}
	}
}

func TestSeal(t *testing.T) {
	r := recorder(t)
	tr := r.Start(fetch)
	var open [48]Span
	for i := range open {
		open[i] = tr.Step("store.request")
	}
	tr.Step("store.request").End()
	tr.Step("git.upload-pack").End()
	tr.End("ok", false)
	d := next(t, r)
	if tr.data != nil || d.n != 1 || d.children[0].name != "git.upload-pack" || d.failed {
		t.Fatal("seal retained recording or exported unfinished steps")
	}
	before := *d
	for _, s := range open {
		s.End()
	}
	tr.Rename(listRefs)
	tr.Step("git.upload-pack").End()
	tr.End("canceled", true)
	if *d != before || r.Drops() != (DropCounts{Sealed: 49, SpanLimit: 1}) || r.active != 0 || len(r.queue) != 0 {
		t.Errorf("changed sealed recording or wrong drops %+v", r.Drops())
	}
}

func TestProbeAndLimits(t *testing.T) {
	r := recorder(t)
	probe := r.Start(push)
	for range 100 {
		probe.Step("store.request").End()
	}
	probe.End("", false)
	probe.Step("cache.wait").End()
	if len(r.queue) != 0 || r.Drops() != (DropCounts{}) {
		t.Fatal("counted an empty probe")
	}
	var active [64]Trace
	for i := range active {
		active[i] = r.Start(push)
	}
	r.Start(push).End("", false)
	for _, tr := range active {
		tr.End("denied", false)
	}
	full := r.Start(forgeRequest)
	for range 128 {
		full.Step("storage.call").End()
	}
	full.End("", false)
	if len(r.queue) != 64 || r.active != 0 || r.Drops() != (DropCounts{ActiveLimit: 1, QueueFull: 128, SpanLimit: 1}) {
		t.Fatalf("active %d, queued %d, drops %+v", r.active, len(r.queue), r.Drops())
	}
	if a, b := next(t, r), next(t, r); a.id == b.id || a.root.id == b.root.id {
		t.Fatal("reused IDs")
	}
}

func TestConcurrentEnd(t *testing.T) {
	r := recorder(t)
	tr := r.Start(approval)
	var wg sync.WaitGroup
	for range 128 {
		wg.Go(func() {
			s := tr.Step("store.request")
			s.End()
			s.End()
		})
	}
	wg.Go(func() { tr.End("replayed", false) })
	tr.End("replayed", false)
	d := next(t, r)
	before := *d
	wg.Wait()
	drops := r.Drops()
	if *d != before || uint64(d.n)+drops.Sealed+drops.SpanLimit != 128 || r.active != 0 || len(r.queue) != 0 {
		t.Fatalf("got %d children, drops %+v", d.n, drops)
	}
}

func TestStop(t *testing.T) {
	r := recorder(t)
	r.Start(fetch).End("ok", false)
	tr := r.Start(fetch)
	s := tr.Step("cache.wait")
	_ = r.Stop()
	_ = r.Stop()
	tr.Rename(listRefs)
	s.End()
	tr.Step("cache.wait").End()
	tr.End("error", true)
	if r.Start(merge).request != nil || r.active != 0 || r.Drops().Sealed != 0 || next(t, r).root.name != fetch {
		t.Fatal("recorded after Stop or lost queued trace")
	}
	if _, ok := <-r.queue; ok {
		t.Fatal("queue still open")
	}
}

func TestConcurrentStop(t *testing.T) {
	r := recorder(t)
	var wg sync.WaitGroup
	for range 64 {
		wg.Go(func() {
			tr := r.Start(forgeRequest)
			tr.Step("storage.call").End()
			tr.Rename(forgeMerge)
			tr.End("", false)
		})
	}
	_ = r.Stop()
	wg.Wait()
	for d := range r.queue {
		if d.root.name != forgeMerge || d.n != 1 || d.children[0].end.IsZero() {
			t.Fatal("queued partial trace at shutdown")
		}
	}
	if r.active != 0 || r.Drops() != (DropCounts{}) {
		t.Fatalf("active %d, drops %+v", r.active, r.Drops())
	}
}

func TestTransaction(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := recorder(t)
		tr := r.Start(forgeRequest)
		start := time.Now()
		time.Sleep(time.Second)
		tr.Transaction(time.Second)
		tr.Transaction(0)
		tr.End("", false)
		d := next(t, r)
		if s := d.children[0]; d.n != 2 || s.name != "postgres.transaction" || !s.start.Equal(start) || !s.end.Equal(d.root.end) {
			t.Fatal("transaction duration or timing changed")
		}
		if s := d.children[1]; !s.start.Equal(s.end) {
			t.Fatal("zero transaction duration changed")
		}
	})
}
