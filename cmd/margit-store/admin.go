package main

import (
	"io"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/KimNorgaard/margit/internal/metrics"
)

// adminHandler serves the probes and the metrics. Neither probe calls the
// store, because every pod shares it: a store outage would make every pod
// unready at once and leave a Service with no endpoints.
func adminHandler(ready *atomic.Bool, reg *metrics.Registry) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /livez", func(w http.ResponseWriter, _ *http.Request) {
		probe(w, http.StatusOK, "ok")
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if ready.Load() {
			probe(w, http.StatusOK, "ok")
			return
		}
		probe(w, http.StatusServiceUnavailable, "starting")
	})
	mux.Handle("GET /metrics", reg)
	return mux
}

func probe(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body+"\n")
}

// storeTimer records the duration of each HTTP request to the object store,
// up to its response headers, by method and status code. It wraps the HTTP
// client below the SDKs, so each retry and each page of a LIST is a request.
type storeTimer struct {
	h    *metrics.Histogram
	next func(*http.Request) (*http.Response, error)
}

func (t storeTimer) Do(r *http.Request) (*http.Response, error) {
	start := time.Now()
	resp, err := t.next(r)
	code := "error"
	if err == nil {
		code = strconv.Itoa(resp.StatusCode)
	}
	t.h.Observe(time.Since(start).Seconds(), r.Method, code)
	return resp, err
}

func (t storeTimer) RoundTrip(r *http.Request) (*http.Response, error) { return t.Do(r) }
