package main

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/internal/metrics"
	"github.com/KimNorgaard/margit/internal/tracing"
)

const metricsPath = "/metrics"

// Bucket bounds in seconds. A merge request has 90 seconds, and a merge that nobody
// commits is canceled some time after its deadline of 15 minutes.
var (
	requestBuckets     = []float64{.005, .025, .1, .25, .5, 1, 2.5, 5, 10, 30, 60, 300}
	settleBuckets      = []float64{.1, .5, 1, 5, 10, 30, 60, 300, 900, 1200, 3600}
	transactionBuckets = []float64{.001, .005, .025, .1, .25, .5, 1, 2.5, 5, 10, 30}
)

type forgeMetrics struct {
	requests, settled, transactions *metrics.Histogram
	stop                            func()
}

// startMetrics serves the metrics at addr until stop is called. With addr ""
// the nil histograms record nothing. store is nil without a database.
func startMetrics(ctx context.Context, addr string, store *profileStore, traces *tracing.Recorder, log *slog.Logger) (forgeMetrics, error) {
	if addr == "" {
		return forgeMetrics{stop: func() {}}, nil
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return forgeMetrics{}, listenError("admin-listen", err)
	}
	reg := metrics.NewRegistry()
	reg.Collect(func(r *metrics.Registry) { traceMetrics(r, traces.Drops()) })
	var m forgeMetrics
	m.requests = reg.Histogram("margit_forge_merge_request_duration_seconds",
		"Duration of merge requests to the Forge API until their answer is ready, by result.", requestBuckets, "result")
	m.settled = reg.Histogram("margit_forge_merge_duration_seconds",
		"Time from the reservation of a merge until the forge recorded its outcome, by outcome.", settleBuckets, "result")
	if store != nil {
		m.observeDatabase(reg, store.db)
	}
	log.InfoContext(ctx, "serving metrics", "addr", ln.Addr().String())
	m.stop = serveMetrics(ctx, ln, reg, log)
	return m, nil
}

func traceMetrics(reg *metrics.Registry, drops tracing.DropCounts) {
	c := reg.Counter("margit_trace_spans_dropped_total", "Trace spans dropped before export, by reason.", "reason")
	c.Add(float64(drops.ActiveLimit), "active_limit")
	c.Add(float64(drops.SpanLimit), "span_limit")
	c.Add(float64(drops.Sealed), "sealed")
	c.Add(float64(drops.QueueFull), "queue_full")
}

// observeDatabase adds the metrics of db to reg. Stats reads only memory.
func (m *forgeMetrics) observeDatabase(reg *metrics.Registry, db *sql.DB) {
	reg.Collect(func(r *metrics.Registry) { poolMetrics(r, db.Stats()) })
	m.transactions = reg.Histogram("margit_forge_db_transaction_duration_seconds",
		"Duration of database transactions, the wait for a connection included, by operation and result.", transactionBuckets, "operation", "result")
}

// Recovery and unsampled requests keep the original metrics observers.
func (m forgeMetrics) background(ctx context.Context) context.Context {
	if m.requests == nil && m.transactions == nil {
		return ctx
	}
	return m.observe(ctx, tracing.Trace{})
}

func (m forgeMetrics) observe(ctx context.Context, tr tracing.Trace) context.Context {
	ctx = pulls.WithMergeObserver(ctx, pulls.MergeObserver{
		Request: func(result string, took time.Duration) {
			tr.Rename("forge.merge")
			m.requests.Observe(took.Seconds(), result)
		},
		Settled: func(result string, age time.Duration) { m.settled.Observe(age.Seconds(), result) },
	})
	return collabdb.WithObserver(ctx, func(operation, result string, took time.Duration) {
		tr.Transaction(took)
		m.transactions.Observe(took.Seconds(), operation, result)
	})
}

// poolMetrics takes one snapshot for all metrics, because separate ones could count a
// connection as both in use and idle.
func poolMetrics(reg *metrics.Registry, s sql.DBStats) {
	reg.GaugeFunc("margit_forge_db_connections_max", "Most connections that the pool may open.",
		func() float64 { return float64(s.MaxOpenConnections) })
	reg.GaugeFunc("margit_forge_db_connections_open", "Open connections, in use or idle.",
		func() float64 { return float64(s.OpenConnections) })
	reg.GaugeFunc("margit_forge_db_connections_in_use", "Connections in use.",
		func() float64 { return float64(s.InUse) })
	reg.GaugeFunc("margit_forge_db_connections_idle", "Idle connections.",
		func() float64 { return float64(s.Idle) })
	reg.CounterFunc("margit_forge_db_connection_waits_total", "Waits for a connection because the pool was full.",
		func() float64 { return float64(s.WaitCount) })
	reg.CounterFunc("margit_forge_db_connection_wait_seconds_total", "Total time of the finished waits for a connection.",
		func() float64 { return s.WaitDuration.Seconds() })
}

// serveMetrics serves reg on ln until stop is called. A failure of the listener ends only
// the metrics.
func serveMetrics(ctx context.Context, ln net.Listener, reg *metrics.Registry, log *slog.Logger) (stop func()) {
	srv := &http.Server{
		Handler:        metricsHandler(reg),
		ReadTimeout:    10 * time.Second,
		WriteTimeout:   10 * time.Second,
		IdleTimeout:    2 * time.Minute,
		MaxHeaderBytes: 32 << 10,
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			log.ErrorContext(ctx, "metrics listener", "error", err)
		}
	}()
	return func() {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()

		// A slow scraper must not hold up the end of the process.
		if err := srv.Shutdown(stopCtx); err != nil {
			_ = srv.Close()
		}
		<-done
	}
}

// metricsHandler isn't a ServeMux, which would redirect a path that isn't clean in place
// of a 404.
func metricsHandler(reg *metrics.Registry) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path != metricsPath:
			http.NotFound(w, r)
		case r.Method != http.MethodGet && r.Method != http.MethodHead:
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		default:
			reg.ServeHTTP(w, r)
		}
	})
}
