package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/metrics"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/tracing"
	"github.com/KimNorgaard/margit/internal/tracingtest"
)

// The repository client records a span without a metrics listener. The
// account directory uses the same bucket through an unobserved client.
func TestTraceStoreRequests(t *testing.T) {
	isolate(t)
	rec, next := tracingtest.Collector(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			w.Header().Set("ETag", `"v"`)
			return
		}
		// Fail the GCS token request locally, before any request to Google.
		http.Error(w, "private-error", http.StatusBadRequest)
	}))
	defer srv.Close()
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", serviceAccount(t, srv.URL))
	for _, cfg := range []storeConfig{
		{store: storeS3, bucket: "private-bucket", s3Endpoint: srv.URL, s3PathStyle: true},
		{store: storeGCS, bucket: "private-bucket"},
	} {
		h := metrics.NewRegistry().Histogram("test_seconds", "Test.", metrics.DefBuckets, "method", "code")
		repos, err := newStore(t.Context(), cfg, h)
		if err != nil {
			t.Fatal(err)
		}
		directory, err := newServingStore(t.Context(), cfg, "ARCHIVE")
		if err != nil {
			t.Fatal(err)
		}
		for want, st := range []objectstore.Putter{directory, repos} {
			tr := rec.Start("push")
			_, err := st.Put(tracing.WithTrace(t.Context(), tr), "private-key", strings.NewReader("v"), 1, objectstore.CreateOnly())
			if cfg.store == storeGCS {
				if !errors.Is(err, objectstore.ErrUnknownOutcome) {
					t.Fatal("expected a GCS transport failure")
				}
				tr.End("error", true)
			} else {
				if err != nil {
					t.Fatal(err)
				}
				tr.End("committed", false)
			}
			b := string(next())
			if got := strings.Count(b, "store.request"); got != want {
				t.Errorf("%s: got %d store requests, want %d", cfg.store, got, want)
			}
			if strings.Contains(b, "private-") || strings.Contains(b, srv.URL) {
				t.Error("trace contains request data or error text")
			}
		}
	}
}

func TestStoreTraceFlags(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "https://private-value")
	cfg := reviewGCConfig(t, "").tracing
	reg := metrics.NewRegistry()
	r, stop, err := startTracing(t.Context(), cfg, reg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	stop()
	if cfg != (tracing.Config{Percent: 1}) || r != nil {
		t.Fatal("enabled tracing by default")
	}
	checkTraceDrops(t, reg, "0")

	base := oidcArgs(t, "http://127.0.0.1:1")
	all := append(set(base, "admin-listen", "127.0.0.1:0"),
		"-trace-collector=https://private-value", "-trace-ca-file=private-value", "-trace-cert-file=private-value", "-trace-key-file=private-value")
	for i, args := range [][]string{
		set(base, "trace-percent", "1"), append(base, "-trace-collector="),
		set(all, "trace-collector", ""), set(all, "trace-ca-file", ""), set(all, "trace-cert-file", ""), set(all, "trace-key-file", ""),
		set(all, "trace-percent", "0"), set(all, "trace-percent", "101"),
	} {
		var log strings.Builder
		if _, err := parseFlags(args, &log); !errors.Is(err, errUsage) || strings.Contains(log.String(), "private-value") {
			t.Errorf("accepted or disclosed incomplete tracing settings in case %d", i)
		}
	}
	for _, args := range [][]string{all, set(all, "trace-collector", "http://private-value")} {
		if err := serve(t.Context(), args, io.Discard); err == nil || !strings.Contains(err.Error(), "tracing") || strings.Contains(err.Error(), "private-value") {
			t.Error("accepted or disclosed invalid tracing files or origin")
		}
	}
}

func checkTraceDrops(t *testing.T, reg *metrics.Registry, sealed string) {
	t.Helper()
	var b strings.Builder
	if _, err := reg.WriteTo(&b); err != nil {
		t.Fatal(err)
	}
	for reason, count := range map[string]string{"active_limit": "0", "span_limit": "0", "sealed": sealed, "queue_full": "0"} {
		if !strings.Contains(b.String(), `margit_trace_spans_dropped_total{reason="`+reason+`"} `+count+"\n") {
			t.Errorf("missing %s drops = %s", reason, count)
		}
	}
}

// Use httptest's identity on both sides of the mTLS connection.
func storeTraceArgs(t *testing.T, handler http.HandlerFunc) []string {
	t.Helper()
	srv := httptest.NewUnstartedServer(handler)
	srv.TLS = &tls.Config{MinVersion: tls.VersionTLS12, ClientAuth: tls.RequireAnyClientCert}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	key, err := x509.MarshalPKCS8PrivateKey(srv.TLS.Certificates[0].PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	cert := writeFile(t, "cert", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})))
	priv := writeFile(t, "key", string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key})))
	return []string{"-trace-collector=" + srv.URL, "-trace-ca-file=" + cert, "-trace-cert-file=" + cert, "-trace-key-file=" + priv, "-trace-percent=100"}
}

func TestStoreTraceShutdown(t *testing.T) {
	got := make(chan struct{}, 4)
	args := storeTraceArgs(t, func(_ http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, req.Body)
		got <- struct{}{}
		<-req.Context().Done()
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reg := metrics.NewRegistry()
	lines := make(logLines, 4)
	r, stop, err := startTracing(ctx, reviewGCConfig(t, "", args...).tracing, reg, slog.New(slog.NewTextHandler(lines, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	checkTraceDrops(t, reg, "0")
	tr := r.Start("fetch")
	tr.End("ok", false)
	tr.Step("cache.wait").End()
	checkTraceDrops(t, reg, "1")
	select {
	case <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("no trace exported")
	}
	// The per-send deadline alone cannot drain all three queued traces.
	for range 3 {
		r.Start("fetch").End("ok", false)
	}
	// Drain must start on cancellation, before the HTTP listener returns.
	cancel()
	deadline := time.After(4 * time.Second)
	for {
		select {
		case line := <-lines:
			if strings.Contains(line, "trace export shutdown timed out") {
				return
			}
		case <-deadline:
			t.Fatal("shutdown failed to bound and report stalled export")
		}
	}
}
