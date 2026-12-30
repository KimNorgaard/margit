package decide_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	collector "go.opentelemetry.io/proto/slim/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/tracing"
	"github.com/KimNorgaard/margit/internal/tracingtest"
)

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
		tr := rec.Start("approval")
		ctx := tracing.WithTrace(t.Context(), tr)
		_, err := d.Approve(ctx, caller(bob), repoID, here, e.approval(op1, 0))
		if err != nil {
			tr.End("error", true)
		} else {
			tr.End("committed", false)
		}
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
