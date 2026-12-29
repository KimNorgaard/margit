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
)

const metricsPath = "/metrics"

// Bucket bounds in seconds. A merge request has 90 seconds, and a merge that nobody
// commits is canceled some time after its deadline of 15 minutes.
var (
	requestBuckets     = []float64{.005, .025, .1, .25, .5, 1, 2.5, 5, 10, 30, 60, 300}
	settleBuckets      = []float64{.1, .5, 1, 5, 10, 30, 60, 300, 900, 1200, 3600}
	transactionBuckets = []float64{.001, .005, .025, .1, .25, .5, 1, 2.5, 5, 10, 30}
)

// startMetrics serves the metrics at addr until stop is called, and returns ctx with the
// observers that record them. With addr "" it does nothing. store is nil without a
// database.
func startMetrics(ctx context.Context, addr string, store *profileStore, log *slog.Logger) (observed context.Context, stop func(), err error) {
	if addr == "" {
		return ctx, func() {}, nil
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return nil, nil, err
	}
	reg := metrics.NewRegistry()
	observed = observeMerges(ctx, reg)
	if store != nil {
		observed = observeDatabase(observed, reg, store.db)
	}
	log.InfoContext(ctx, "serving metrics", "addr", ln.Addr().String())
	return observed, serveMetrics(ctx, ln, reg, log), nil
}

func observeMerges(ctx context.Context, reg *metrics.Registry) context.Context {
	requests := reg.Histogram("margit_forge_merge_request_duration_seconds",
		"Duration of merge requests to the Forge API until their answer is ready, by result.", requestBuckets, "result")
	settled := reg.Histogram("margit_forge_merge_duration_seconds",
		"Time from the reservation of a merge until the forge recorded its outcome, by outcome.", settleBuckets, "result")
	return pulls.WithMergeObserver(ctx, pulls.MergeObserver{
		Request: func(result string, took time.Duration) { requests.Observe(took.Seconds(), result) },
		Settled: func(result string, age time.Duration) { settled.Observe(age.Seconds(), result) },
	})
}

// observeDatabase adds the metrics of db to reg. Stats reads only memory.
func observeDatabase(ctx context.Context, reg *metrics.Registry, db *sql.DB) context.Context {
	reg.Collect(func(r *metrics.Registry) { poolMetrics(r, db.Stats()) })
	seconds := reg.Histogram("margit_forge_db_transaction_duration_seconds",
		"Duration of database transactions, the wait for a connection included, by operation and result.", transactionBuckets, "operation", "result")
	return collabdb.WithObserver(ctx, func(operation, result string, took time.Duration) {
		seconds.Observe(took.Seconds(), operation, result)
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
