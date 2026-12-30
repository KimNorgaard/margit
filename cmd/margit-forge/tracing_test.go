package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json/v2"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/metrics"
	"github.com/KimNorgaard/margit/internal/tracing"
)

// traceCollector reuses httptest's identity as the test client certificate.
// internal/tracing tests trust, the full decoded allowlist and reply handling.
func traceCollector(t *testing.T, stall bool) ([]string, <-chan string) {
	t.Helper()
	got := make(chan string, 16)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil || r.RequestURI != "/v1/traces" || r.Header.Get("Content-Type") != "application/x-protobuf" {
			t.Error("invalid trace export")
		}
		select {
		case got <- string(b):
		default:
			t.Error("unexpected extra export")
		}
		if stall {
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	srv.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	key, err := x509.MarshalPKCS8PrivateKey(srv.TLS.Certificates[0].PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	cert := writeFile(t, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})))
	priv := writeFile(t, string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key})))
	return []string{"-trace-collector=" + srv.URL, "-trace-ca-file=" + cert, "-trace-cert-file=" + cert, "-trace-key-file=" + priv, "-trace-percent=100"}, got
}

func wantTrace(t *testing.T, got <-chan string, root string) string {
	t.Helper()
	select {
	case b := <-got:
		for _, name := range []string{"margit-forge", "service.name", root} {
			if !strings.Contains(b, name) {
				t.Fatalf("trace missing %q", name)
			}
		}
		return b
	case <-time.After(5 * time.Second):
		t.Fatal("collector received no trace")
		return ""
	}
}

func TestTraceFlags(t *testing.T) {
	for _, opt := range [][]string{
		{"-trace-percent=1"},
		{"-trace-collector="},
		{"-trace-key-file=private"},
		{"-trace-collector=https://private"},
		{"-trace-collector=http://private"},
		{"-trace-collector=https://private", "-trace-percent=0"},
		{"-trace-collector=https://private", "-trace-percent=101"},
	} {
		var log strings.Builder
		args := append([]string{"serve", "-listen=127.0.0.1:0", "-storage-url=https://git.example.com"}, opt...)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		err := run(ctx, args, io.Discard, &log)
		cancel()
		if err == nil || !strings.Contains(err.Error(), "tracing") || strings.Contains(err.Error()+log.String(), "private") {
			t.Errorf("accepted or disclosed invalid trace flags %v", opt)
		}
	}
}

func TestForgeTracing(t *testing.T) {
	opts, got := traceCollector(t, false)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", strings.TrimPrefix(opts[0], "-trace-collector="))
	p := newIdP(t)
	const tok = "mgt_private"
	store := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, h := range []string{"Traceparent", "Tracestate", "Baggage", "Cookie"} {
			if r.Header.Get(h) != "" {
				t.Errorf("forwarded %s", h)
			}
		}
		auth := r.Header.Get("Authorization")
		switch {
		case r.URL.Path == "/-/sessions/token" && auth == "Bearer "+keyText(1):
			writeJSON(w, map[string]string{"token": tok})
		case r.URL.Path == "/-/api/v1/orgs/acme/repos" && auth == "Bearer "+tok:
			_, _ = io.WriteString(w, `{"repositories":[]}`)
		default:
			t.Error("unexpected storage call or credential")
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer store.Close()
	args := append(flags(authArgs(t, p.URL)), "-storage-url="+store.URL)
	for _, enabled := range []bool{false, true} {
		if enabled {
			args = append(args, opts...)
		}
		base, stop := startForge(t, args)
		send(t, http.MethodGet, base+"/-/assets/menus.js")
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/acme?token=private", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Traceparent", "00-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-bbbbbbbbbbbbbbbb-01")
		req.Header.Set("Tracestate", "tenant=private")
		req.Header.Set("Baggage", "token=private")
		req.AddCookie(&http.Cookie{Name: "__Host-margit-forge-session", Value: reviewerRepo + "." + keyText(7)})
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		log := stop()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status %d", resp.StatusCode)
		}
		if enabled {
			b := wantTrace(t, got, "forge.request")
			if strings.Count(b, "storage.call") != 2 {
				t.Fatal("missing or repeated session or repository call")
			}
			for _, secret := range []string{"acme", "private", reviewerRepo, keyText(1), keyText(7), store.URL, strings.Repeat("\xaa", 16)} {
				if strings.Contains(b+log, secret) {
					t.Error("private data in trace or log")
				}
			}
		}
		if len(got) != 0 {
			t.Error("traced an asset, traced while disabled or duplicated a request")
		}
	}
}

func TestTraceShutdown(t *testing.T) {
	opts, got := traceCollector(t, true)
	base, stop := startForge(t, append(opts, "-storage-url="+orgStorage(t, "acme")))
	send(t, http.MethodGet, base+"/acme")
	wantTrace(t, got, "forge.request")
	// Leave multiple traces queued so the per-send deadline alone cannot drain them.
	for range 3 {
		if status, _ := send(t, http.MethodGet, base+"/acme"); status != http.StatusOK {
			t.Fatal("collector affected a request")
		}
	}
	start := time.Now()
	log := stop()
	if time.Since(start) > 4*time.Second || strings.Count(log, "trace export shutdown timed out") != 1 {
		t.Error("shutdown failed to bound and report a stalled collector")
	}
}

func TestTraceDrops(t *testing.T) {
	reg := metrics.NewRegistry()
	traceMetrics(reg, tracing.DropCounts{ActiveLimit: 1, SpanLimit: 2, Sealed: 3, QueueFull: 4})
	const prefix = "margit_trace_spans_dropped_total"
	wantLines(t, "trace drops", render(t, reg), prefix+`{reason="active_limit"} 1`, prefix+`{reason="span_limit"} 2`,
		prefix+`{reason="sealed"} 3`, prefix+`{reason="queue_full"} 4`)
}

// Reading one byte of the worker's warning keeps the stderr pipe and
// slog's handler lock occupied until after serve returns.
func TestTraceShutdownBlockedLog(t *testing.T) {
	args, got := traceCollector(t, true)
	args = append(args, "-listen=127.0.0.1:0", "-storage-url="+orgStorage(t, "acme"))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	logs, stderr := io.Pipe()
	defer func() { _ = logs.Close() }()
	done := make(chan error, 1)
	go func() {
		done <- serve(ctx, args, stderr)
		_ = stderr.Close()
	}()
	line, err := bufio.NewReader(logs).ReadString('\n')
	if err != nil {
		t.Fatalf("no listener: %v", <-done)
	}
	var startup struct {
		Addr string `json:"addr"`
	}
	if err := json.Unmarshal([]byte(line), &startup); err != nil {
		t.Fatal(err)
	}
	send(t, http.MethodGet, "http://"+startup.Addr+"/acme")
	wantTrace(t, got, "forge.request")
	blocked := make(chan error, 1)
	go func() {
		_, err := io.ReadFull(logs, make([]byte, 1))
		blocked <- err
	}()
	select {
	case err := <-blocked:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no worker warning")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("trace timeout warning held up shutdown")
	}
}
