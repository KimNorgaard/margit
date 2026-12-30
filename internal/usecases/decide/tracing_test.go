package decide_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	collector "go.opentelemetry.io/proto/slim/otlp/collector/trace/v1"
	trace "go.opentelemetry.io/proto/slim/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/tracing"
	"github.com/KimNorgaard/margit/internal/tracingtest"
	"github.com/KimNorgaard/margit/internal/wal"
)

func checkDecisionTraces(t *testing.T, rec *tracing.Recorder, next func() []byte, operation string, results ...string) {
	t.Helper()
	// The worker exports in order. A push after the decisions would expose
	// an extra trace for a retry, withdrawal or cancellation.
	rec.Start("push").End("committed", false)
	for _, result := range results {
		checkDecisionTrace(t, next(), operation, result)
	}
	checkDecisionTrace(t, next(), "push", "committed")
}

func checkDecisionTrace(t *testing.T, data []byte, operation, result string) {
	t.Helper()
	for _, private := range []string{repoID, op1, op2, alice.Subject, bob.Subject, alice.TokenID, bob.TokenID, devRef, client, "private authorization failure"} {
		if bytes.Contains(data, []byte(private)) {
			t.Error("trace contains request data or error text")
		}
	}
	var msg collector.ExportTraceServiceRequest
	if err := proto.Unmarshal(data, &msg); err != nil {
		t.Fatal(err)
	}
	root := msg.GetResourceSpans()[0].GetScopeSpans()[0].GetSpans()[0]
	a := root.GetAttributes()
	if root.GetName() != operation || len(a) != 1 || a[0].GetKey() != "margit.result" || a[0].GetValue().GetStringValue() != result {
		t.Fatalf("got %v, want %s %s", root, operation, result)
	}
	failed := result != "committed" && result != "replayed"
	if (root.GetStatus().GetCode() == trace.Status_STATUS_CODE_ERROR) != failed {
		t.Errorf("%s %s: unexpected status %v", operation, result, root.GetStatus())
	}
}

func TestTraceSlot(t *testing.T) {
	rec, next := tracingtest.Collector(t)
	e := newEnv(t)
	for _, refusal := range []error{errors.New("no slot"), nil} {
		d := e.pod(nil)
		d.Slot = func(_ context.Context, run func() error) error {
			if refusal != nil {
				return refusal
			}
			return run()
		}
		d.Tracing = rec
		_, err := e.approve(d, bob, e.approval(op1, 0))
		if !errors.Is(err, refusal) {
			t.Fatalf("Approve = %v, want %v", err, refusal)
		}

		var msg collector.ExportTraceServiceRequest
		if err := proto.Unmarshal(next(), &msg); err != nil {
			t.Fatal(err)
		}
		var waits int
		var end, firstGit uint64
		for _, span := range msg.GetResourceSpans()[0].GetScopeSpans()[0].GetSpans() {
			if span.GetName() == "queue.read_slot" {
				waits++
				end = span.GetEndTimeUnixNano()
			}
			if strings.HasPrefix(span.GetName(), "git.") && (firstGit == 0 || span.GetStartTimeUnixNano() < firstGit) {
				firstGit = span.GetStartTimeUnixNano()
			}
		}
		if waits != 1 || end == 0 {
			t.Errorf("Approve returned %v with %d waits ending at %d, want one finished wait", err, waits, end)
		}
		if refusal != nil && firstGit != 0 {
			t.Error("git ran without a slot")
		}
		if refusal == nil && firstGit < end {
			t.Errorf("first git start %d, want at or after the wait ended at %d", firstGit, end)
		}
	}
}

// A rival changes only the default branch. The merge can still commit
// on the last attempt, even with both store request budgets exhausted.
func TestTraceMergeRetries(t *testing.T) {
	e := newMergeEnv(t)
	calls := 0
	m := merger(e.pod(func() {
		calls++
		if calls <= 5 {
			branch := []string{mainRef, devRef}[calls%2]
			if _, err := e.w.SetDefaultBranch(t.Context(), wal.Actor{}, repoID, e.snapshot(), []byte(branch)); err != nil {
				t.Fatal(err)
			}
		}
	}))
	rec, next := tracingtest.Collector(t)
	m.Decider.Tracing = rec
	r := mergeBy(alice, e.binding(nil))
	filled := false
	r.Forge.Authorize = func(ctx context.Context) (string, error) {
		if !filled {
			filled = true
			tr := tracing.FromContext(ctx)
			for range 128 {
				tr.Step("store.request").End()
				tr.CommitRequest().End()
			}
		}
		return client, nil
	}
	got, err := m.Merge(t.Context(), r)
	if err != nil || got.Operation.GetOutcome() != committed || calls != 6 || e.side() != e.source {
		t.Fatalf("Merge = %v, %v after %d attempts, want committed after 6", got, err, calls)
	}
	data := next()
	if n := bytes.Count(data, []byte("store.request")); n != 48+24 {
		t.Errorf("got %d store requests, want both budgets full", n)
	}
	checkDecisionTrace(t, data, "merge", "committed")
	checkRetrySpans(t, data)
}

// Slots are claimed in start order. Every CAS must fit inside the
// publication of its own round, but both are direct children of the root.
func checkRetrySpans(t *testing.T, data []byte) {
	t.Helper()
	var msg collector.ExportTraceServiceRequest
	if err := proto.Unmarshal(data, &msg); err != nil {
		t.Fatal(err)
	}
	spans := msg.GetResourceSpans()[0].GetScopeSpans()[0].GetSpans()
	var pubs, swaps int
	var start, end uint64
	for _, span := range spans[1:] {
		switch span.GetName() {
		case "wal.publish":
			if pubs != swaps || span.GetStartTimeUnixNano() < end {
				t.Fatalf("overlapping or incomplete publication in round %d", pubs)
			}
			start, end = span.GetStartTimeUnixNano(), span.GetEndTimeUnixNano()
			pubs++
		case "manifest.cas":
			swaps++
			if swaps != pubs || span.GetStartTimeUnixNano() < start || span.GetEndTimeUnixNano() > end {
				t.Fatalf("CAS %d outside its publication", swaps)
			}
		default:
			continue
		}
		if !bytes.Equal(span.GetParentSpanId(), spans[0].GetSpanId()) || len(span.GetAttributes()) != 0 || span.GetStatus() != nil {
			t.Errorf("unexpected publication child %v", span)
		}
	}
	if pubs != 6 || swaps != 6 {
		t.Errorf("got %d publications and %d CAS spans, want six of each", pubs, swaps)
	}
}
