package tracing

import (
	"strings"
	"testing"
	"time"

	collector "go.opentelemetry.io/proto/slim/otlp/collector/trace/v1"
	common "go.opentelemetry.io/proto/slim/otlp/common/v1"
	resource "go.opentelemetry.io/proto/slim/otlp/resource/v1"
	trace "go.opentelemetry.io/proto/slim/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

func TestOTLPFields(t *testing.T) {
	const private = "private/repo?token=secret"
	r := recorder(t)
	for _, tc := range []struct {
		root, rename, result, step string
		service, attr              string
		failed                     bool
		kind                       trace.Span_SpanKind
	}{
		{push, "", "committed", "git.receive-pack", "margit-store", "committed", true, trace.Span_SPAN_KIND_INTERNAL},
		{fetch, "", "ok", "store.request", "margit-store", "ok", false, trace.Span_SPAN_KIND_CLIENT},
		{fetch, listRefs, "ok", "queue.read_slot", "margit-store", "ok", false, trace.Span_SPAN_KIND_INTERNAL},
		{"push.advertise", "", private, "cache.wait", "margit-store", "", true, trace.Span_SPAN_KIND_INTERNAL},
		{approval, "", "replayed", "wal.publish", "margit-store", "replayed", false, trace.Span_SPAN_KIND_INTERNAL},
		{merge, "", private, "manifest.cas", "margit-store", resultError, true, trace.Span_SPAN_KIND_INTERNAL},
		{forgeRequest, "", private, "storage.call", "margit-forge", "", false, trace.Span_SPAN_KIND_CLIENT},
		{forgeRequest, forgeMerge, "committed", "postgres.transaction", "margit-forge", "", false, trace.Span_SPAN_KIND_INTERNAL},
	} {
		tr := r.Start(tc.root)
		tr.Step(private).End()
		tr.Step(tc.step).End()
		tr.Rename(tc.rename)
		tr.End(tc.result, tc.failed)
		d := next(t, r)
		body, ok := d.marshalOTLP()
		if !ok {
			t.Fatalf("marshal %s", tc.root)
		}
		var got collector.ExportTraceServiceRequest
		if err := proto.Unmarshal(body, &got); err != nil {
			t.Fatal(err)
		}
		// Compare the entire message so a new field carrying request data
		// cannot slip past a check of the expected attributes alone.
		root := expectedSpan(d, &d.root, tc.root, trace.Span_SPAN_KIND_SERVER)
		if tc.rename != "" {
			root.Name = tc.rename
		}
		if tc.attr != "" {
			root.Attributes = wantAttribute("margit.result", tc.attr)
		}
		if tc.failed {
			root.Status = &trace.Status{Code: trace.Status_STATUS_CODE_ERROR}
		}
		step := expectedSpan(d, &d.children[0], tc.step, tc.kind)
		step.ParentSpanId = d.root.id[:]
		want := &collector.ExportTraceServiceRequest{ResourceSpans: []*trace.ResourceSpans{{
			Resource:   &resource.Resource{Attributes: wantAttribute("service.name", tc.service)},
			ScopeSpans: []*trace.ScopeSpans{{Spans: []*trace.Span{root, step}}},
		}}}
		if !proto.Equal(&got, want) {
			t.Errorf("unexpected OTLP fields for %s / %s", tc.root, tc.step)
		}
	}
}

func expectedSpan(d *recording, s *span, name string, kind trace.Span_SpanKind) *trace.Span {
	base := d.root.start
	return &trace.Span{
		Name: name, Kind: kind, TraceId: d.id[:], SpanId: s.id[:], Flags: 1,
		StartTimeUnixNano: uint64(base.UnixNano() + s.start.Sub(base).Nanoseconds()),
		EndTimeUnixNano:   uint64(base.UnixNano() + s.end.Sub(base).Nanoseconds()),
	}
}

func wantAttribute(key, value string) []*common.KeyValue {
	return []*common.KeyValue{{Key: key, Value: &common.AnyValue{Value: &common.AnyValue_StringValue{StringValue: value}}}}
}

func TestOTLPBounds(t *testing.T) {
	r := recorder(t)
	tr := r.Start(forgeRequest)
	for range 127 {
		tr.Step("postgres.transaction").End()
	}
	tr.End("", false)
	d := next(t, r)
	body, ok := d.marshalOTLP()
	if !ok || len(body) > 64<<10 {
		t.Fatalf("full trace, ok %t, bytes %d", ok, len(body))
	}
	var got collector.ExportTraceServiceRequest
	if err := proto.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	spans := got.GetResourceSpans()[0].GetScopeSpans()[0].GetSpans()
	if len(spans) != 128 {
		t.Fatalf("got %d spans", len(spans))
	}
	for i, s := range spans[1:] {
		want := expectedSpan(d, &d.children[i], "postgres.transaction", trace.Span_SPAN_KIND_INTERNAL)
		want.ParentSpanId = d.root.id[:]
		if !proto.Equal(s, want) {
			t.Fatalf("wrong child %d", i)
		}
	}

	// Simulate malformed internal records, beyond the recorder's fixed vocabulary.
	for _, name := range []string{strings.Repeat("x", 64<<10), "\xff"} {
		d.root.name = name
		if b, ok := d.marshalOTLP(); ok || b != nil {
			t.Fatal("encoded oversized or malformed message")
		}
	}
	d.root.name = forgeRequest
	d.children[0].end = d.children[0].start.Add(-time.Second)
	if _, ok := d.marshalOTLP(); ok {
		t.Fatal("encoded negative duration")
	}
	d.root.start = time.Unix(-1, 0)
	if _, ok := d.marshalOTLP(); ok {
		t.Fatal("encoded negative timestamp")
	}
}

func TestRejectedSpans(t *testing.T) {
	d := recording{n: 2}
	for _, tc := range []struct {
		n         int64
		message   string
		confirmed bool
	}{
		{0, "", true},
		{0, "private warning", true},
		{1, "private reason", true},
		{3, "", true},
		{-1, "", false},
		{4, "", false},
		// Two tags and two lengths take six bytes at this boundary.
		{0, strings.Repeat("x", 16384-6), true},
		{0, strings.Repeat("x", 16385-6), false},
	} {
		reply := &collector.ExportTraceServiceResponse{PartialSuccess: &collector.ExportTracePartialSuccess{
			RejectedSpans: tc.n, ErrorMessage: tc.message,
		}}
		body, err := proto.Marshal(reply)
		if err != nil {
			t.Fatal(err)
		}
		got, ok := d.rejectedSpans(body)
		if ok != tc.confirmed || ok && got != tc.n || !ok && got != 0 {
			t.Errorf("%d rejections in %d bytes: got %d, confirmed %t", tc.n, len(body), got, ok)
		}
	}
	if n, ok := d.rejectedSpans(nil); !ok || n != 0 {
		t.Fatal("empty protobuf reply must confirm success")
	}
	for _, bad := range [][]byte{{0xff}, {10, 2, 8}, {10, 3, 18, 1, 255}} {
		if _, ok := d.rejectedSpans(bad); ok {
			t.Error("confirmed malformed protobuf")
		}
	}
}

func FuzzRejectedSpans(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{10, 2, 8, 2})
	f.Add([]byte{10, 1, 255})
	f.Fuzz(func(t *testing.T, body []byte) {
		d := recording{n: 1}
		n, ok := d.rejectedSpans(body)
		if !ok && n != 0 || ok && (n < 0 || n > 2 || len(body) > 16<<10) {
			t.Fatalf("rejected %d, confirmed %t", n, ok)
		}
	})
}
