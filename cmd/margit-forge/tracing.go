package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/KimNorgaard/margit/internal/tracing"
)

func addTraceFlags(fs *flag.FlagSet) *tracing.Config {
	var cfg tracing.Config
	fs.StringVar(&cfg.Collector, "trace-collector", "", "in-cluster HTTPS collector `origin` for OTLP traces (requires all three trace files)")
	fs.StringVar(&cfg.CAFile, "trace-ca-file", "", "PEM `file` of trusted collector CAs")
	fs.StringVar(&cfg.CertFile, "trace-cert-file", "", "PEM `file` of the tracing client certificate chain")
	fs.StringVar(&cfg.KeyFile, "trace-key-file", "", "PEM `file` of the tracing client key")
	fs.IntVar(&cfg.Percent, "trace-percent", 1, "percentage of requests to trace, from 1 to 100")
	return &cfg
}

type forgeTracing struct {
	recorder *tracing.Recorder
	storage  *http.Client
	stop     func()
}

// tracingEnabled reports whether any trace flag is set, even to its default.
// Every one of them needs a collector.
func tracingEnabled(fs *flag.FlagSet, cfg tracing.Config) (bool, error) {
	var enabled bool
	fs.Visit(func(f *flag.Flag) { enabled = enabled || strings.HasPrefix(f.Name, "trace-") })
	if enabled && cfg.Collector == "" {
		return false, errors.New("tracing requires -trace-collector")
	}
	return enabled, nil
}

func startTracing(ctx context.Context, fs *flag.FlagSet, cfg tracing.Config, log *slog.Logger) (forgeTracing, error) {
	enabled, err := tracingEnabled(fs, cfg)
	if err != nil {
		return forgeTracing{}, err
	}
	if !enabled {
		return forgeTracing{stop: func() {}}, nil
	}
	r, err := tracing.New(cfg, log)
	if err != nil {
		return forgeTracing{}, err
	}
	// Drain while the public listener waits for requests. Also join the
	// drain on return, including startup errors before a signal arrives.
	stop := sync.OnceFunc(func() {
		if err := r.Stop(); err != nil {
			warnTraceTimeout(ctx, log)
		}
	})
	cancel := context.AfterFunc(ctx, stop)
	return forgeTracing{
		recorder: r,
		storage:  &http.Client{Transport: tracedTransport{http.DefaultTransport}},
		stop:     func() { cancel(); stop() },
	}, nil
}

// The worker may hold the log handler's lock while blocked writing stderr.
// Give the final warning a chance to reach a healthy sink without waiting
// indefinitely for a blocked one.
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

type traceKey struct{}

func (m forgeMetrics) traceRequests(r *tracing.Recorder, next http.Handler) http.Handler {
	if r == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasPrefix(req.URL.Path, "/-/assets/") {
			next.ServeHTTP(w, req)
			return
		}
		trace := r.Start("forge.request")
		if trace == (tracing.Trace{}) {
			next.ServeHTTP(w, req)
			return
		}
		defer trace.End("", false)
		ctx := context.WithValue(req.Context(), traceKey{}, trace)
		next.ServeHTTP(w, req.WithContext(m.observe(ctx, trace)))
	})
}

// Time only the trip to response headers. The client owns the credentials,
// body, cancellation and redirect policy.
type tracedTransport struct{ next http.RoundTripper }

func (t tracedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if trace, ok := req.Context().Value(traceKey{}).(tracing.Trace); ok {
		defer trace.Step("storage.call").End()
	}
	return t.next.RoundTrip(req)
}
