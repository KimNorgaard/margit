package tracing

import (
	collector "go.opentelemetry.io/proto/slim/otlp/collector/trace/v1"
	common "go.opentelemetry.io/proto/slim/otlp/common/v1"
	resource "go.opentelemetry.io/proto/slim/otlp/resource/v1"
	trace "go.opentelemetry.io/proto/slim/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

const (
	maxRequest  = 64 << 10
	maxResponse = 16 << 10
)

func attribute(key, value string) *common.KeyValue {
	return &common.KeyValue{Key: key, Value: &common.AnyValue{Value: &common.AnyValue_StringValue{StringValue: value}}}
}

// Use one wall clock reading for the whole trace so a clock adjustment cannot
// put a child before its parent or a span's end before its start.
func (d *recording) otlpSpan(s *span) *trace.Span {
	base := d.root.start
	start := base.Add(s.start.Sub(base)).UnixNano()
	end := base.Add(s.end.Sub(base)).UnixNano()
	if start < 0 || end < 0 || end < start {
		return nil
	}
	return &trace.Span{
		TraceId: d.id[:], SpanId: s.id[:], Name: s.name,
		StartTimeUnixNano: uint64(start), EndTimeUnixNano: uint64(end),
		Flags: 1, // sampled
	}
}

// marshalOTLP encodes one sealed recording. Only the recorder chooses names
// and results. Neither the service nor any other field comes from the caller.
func (d *recording) marshalOTLP() ([]byte, bool) {
	service := "margit-store"
	if d.root.name == forgeRequest || d.root.name == forgeMerge {
		service = "margit-forge"
	}
	root := d.otlpSpan(&d.root)
	if root == nil {
		return nil, false
	}
	root.Kind = trace.Span_SPAN_KIND_SERVER
	if d.result != "" {
		root.Attributes = []*common.KeyValue{attribute("margit.result", d.result)}
	}
	if d.failed {
		root.Status = &trace.Status{Code: trace.Status_STATUS_CODE_ERROR}
	}
	spans := make([]*trace.Span, 1+int(d.n))
	spans[0] = root
	for i := range d.children[:d.n] {
		child := d.otlpSpan(&d.children[i])
		if child == nil {
			return nil, false
		}
		child.ParentSpanId = d.root.id[:]
		child.Kind = trace.Span_SPAN_KIND_INTERNAL
		if child.GetName() == "store.request" || child.GetName() == "storage.call" {
			child.Kind = trace.Span_SPAN_KIND_CLIENT
		}
		spans[i+1] = child
	}
	req := &collector.ExportTraceServiceRequest{ResourceSpans: []*trace.ResourceSpans{{
		Resource:   &resource.Resource{Attributes: []*common.KeyValue{attribute("service.name", service)}},
		ScopeSpans: []*trace.ScopeSpans{{Spans: spans}},
	}}}
	if proto.Size(req) > maxRequest {
		return nil, false
	}
	data, err := proto.Marshal(req)
	if err != nil {
		return nil, false
	}
	return data, true
}

// rejectedSpans interprets the body of a protobuf 200 reply. A false result
// leaves delivery unconfirmed. Never return the collector's diagnostic text.
func (d *recording) rejectedSpans(body []byte) (rejected int64, confirmed bool) {
	if len(body) > maxResponse {
		return 0, false
	}
	var reply collector.ExportTraceServiceResponse
	if err := (proto.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(body, &reply); err != nil {
		return 0, false
	}
	n := reply.GetPartialSuccess().GetRejectedSpans()
	if n < 0 || n > int64(d.n)+1 {
		return 0, false
	}
	return n, true
}
