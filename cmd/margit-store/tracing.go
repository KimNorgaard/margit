package main

import (
	"context"
	"flag"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/KimNorgaard/margit/internal/metrics"
	"github.com/KimNorgaard/margit/internal/tracing"
)

func addTraceFlags(fs *flag.FlagSet, cfg *tracing.Config) {
	fs.StringVar(&cfg.Collector, "trace-collector", "", "in-cluster HTTPS collector `origin` for OTLP traces (requires all three trace files)")
	fs.StringVar(&cfg.CAFile, "trace-ca-file", "", "PEM `file` of trusted collector CAs")
	fs.StringVar(&cfg.CertFile, "trace-cert-file", "", "PEM `file` of the tracing client certificate chain")
	fs.StringVar(&cfg.KeyFile, "trace-key-file", "", "PEM `file` of the tracing client key")
	fs.IntVar(&cfg.Percent, "trace-percent", 1, "percentage of requests to trace, from 1 to 100")
}

func checkTraceFlags(fs *flag.FlagSet, cfg tracing.Config) string {
	// Even an explicit default such as -trace-percent=1 requires a collector.
	var enabled bool
	fs.Visit(func(f *flag.Flag) { enabled = enabled || strings.HasPrefix(f.Name, "trace-") })
	if enabled && (cfg.Collector == "" || cfg.CAFile == "" || cfg.CertFile == "" || cfg.KeyFile == "") {
		return "tracing requires -trace-collector, -trace-ca-file, -trace-cert-file and -trace-key-file"
	}
	if cfg.Percent < 1 || cfg.Percent > 100 {
		return "-trace-percent must be between 1 and 100"
	}
	return ""
}

func startTracing(ctx context.Context, cfg tracing.Config, reg *metrics.Registry, log *slog.Logger) (*tracing.Recorder, func(), error) {
	r, err := tracing.New(cfg, log)
	if err != nil {
		return nil, nil, err
	}
	reg.Collect(func(out *metrics.Registry) { traceMetrics(out, r.Drops()) })
	if r == nil {
		return nil, func() {}, nil
	}

	// Start draining alongside HTTP shutdown. Join the same drain on
	// return, including startup errors before a signal arrives.
	stop := sync.OnceFunc(func() {
		if err := r.Stop(); err != nil {
			warnTraceTimeout(ctx, log)
		}
	})
	cancel := context.AfterFunc(ctx, stop)
	return r, func() { cancel(); stop() }, nil
}

// The worker may hold the log handler lock while blocked writing stderr.
// Bound the wait for the timeout warning too.
func warnTraceTimeout(ctx context.Context, log *slog.Logger) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		log.WarnContext(ctx, "trace export shutdown timed out")
	}()
	select {
	case <-done:
	case <-time.After(100 * time.Millisecond):
	}
}

func traceMetrics(reg *metrics.Registry, drops tracing.DropCounts) {
	c := reg.Counter("margit_trace_spans_dropped_total", "Trace spans dropped before export, by reason.", "reason")
	c.Add(float64(drops.ActiveLimit), "active_limit")
	c.Add(float64(drops.SpanLimit), "span_limit")
	c.Add(float64(drops.Sealed), "sealed")
	c.Add(float64(drops.QueueFull), "queue_full")
}
