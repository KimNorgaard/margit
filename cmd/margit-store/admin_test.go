package main

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/metrics"
)

func TestAdminHandler(t *testing.T) {
	var ready atomic.Bool
	reg := metrics.NewRegistry()
	reg.Counter("test_total", "Test.").Inc()
	srv := httptest.NewServer(adminHandler(&ready, reg))
	t.Cleanup(srv.Close)

	check := func(method, path string, want int, body string) {
		t.Helper()
		req, _ := http.NewRequestWithContext(t.Context(), method, srv.URL+path, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != want || !strings.Contains(string(b), body) {
			t.Errorf("%s %s = %d %q, want %d with %q", method, path, resp.StatusCode, b, want, body)
		}
	}
	check(http.MethodGet, "/livez", http.StatusOK, "ok")
	check(http.MethodGet, "/readyz", http.StatusServiceUnavailable, "starting")
	ready.Store(true)
	check(http.MethodGet, "/readyz", http.StatusOK, "ok")
	check(http.MethodHead, "/readyz", http.StatusOK, "")
	check(http.MethodGet, "/metrics", http.StatusOK, "test_total 1")
	check(http.MethodPost, "/metrics", http.StatusMethodNotAllowed, "")
	check(http.MethodGet, "/other", http.StatusNotFound, "")
}

func TestStoreTimer(t *testing.T) {
	reg := metrics.NewRegistry()
	h := reg.Histogram("test_seconds", "Test.", metrics.DefBuckets, "method", "code")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusPreconditionFailed)
	}))
	client := &http.Client{Transport: storeTimer{h: h, next: http.DefaultTransport.RoundTrip}}
	for range 2 {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPut, srv.URL, nil)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}
	srv.Close()
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, nil)
	if resp, err := client.Do(req); err == nil {
		_ = resp.Body.Close()
		t.Fatal("request to a closed server succeeded")
	}

	var b strings.Builder
	if _, err := reg.WriteTo(&b); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`test_seconds_count{method="PUT",code="412"} 2`, `test_seconds_count{method="GET",code="error"} 1`} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("output lacks %s:\n%s", want, b.String())
		}
	}
}

func TestAdminListenFlag(t *testing.T) {
	isolate(t)
	base := []string{"-store=s3", "-bucket=b", "-signing-key-dir=" + keyDir, "-token-key-dir=" + tokenKeyDir, "-trusted-key-ids=" + strings.Join(trustedIDs(t), ",")}
	for _, tc := range []struct {
		args []string
		want string
	}{{base, ":8081"}, {append(base, "-admin-listen=127.0.0.1:9"), "127.0.0.1:9"}} {
		c, err := parseFlags(tc.args, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		if c.adminListen != tc.want {
			t.Errorf("parseFlags(%q).adminListen = %q, want %q", tc.args, c.adminListen, tc.want)
		}
	}
}

// While startup waits on a store that doesn't answer, the pod is live and not
// ready.
func TestServeProbesDuringStartup(t *testing.T) {
	isolate(t)
	hang := make(chan struct{})
	store := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-hang:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(store.Close)
	t.Cleanup(func() { close(hang) })
	admin, listen := freeAddr(t), freeAddr(t)
	args := []string{
		"serve", "-admin-listen=" + admin, "-listen=" + listen, "-store=s3", "-bucket=b", "-signing-key-dir=" + keyDir, "-token-key-dir=" + tokenKeyDir, "-cache-dir=" + t.TempDir(),
		"-trusted-key-ids=" + strings.Join(trustedIDs(t), ","), "-s3-endpoint=" + store.URL, "-s3-path-style",
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- run(ctx, args, io.Discard, io.Discard) }()

	// A failed check still stops run before t.Context ends and TempDir is
	// removed.
	var runErr error
	stop := sync.OnceFunc(func() { cancel(); runErr = <-done })
	defer stop()

	get := func(path string) int {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+admin+path, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	for deadline := time.Now().Add(10 * time.Second); get("/livez") != http.StatusOK; {
		if time.Now().After(deadline) {
			t.Fatal("/livez never answered 200")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if code := get("/readyz"); code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz = %d during startup, want 503", code)
	}

	// The probe hangs on the store, so the Git listener isn't open yet.
	if c, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", listen); err == nil {
		_ = c.Close()
		t.Fatal("the Git listener accepted a connection before the probe finished")
	}
	stop()
	if runErr == nil {
		t.Fatal("run = nil after startup was canceled")
	}
	if code := get("/livez"); code != 0 {
		t.Fatalf("/livez = %d after run returned, want no listener", code)
	}
}

func TestDirSize(t *testing.T) {
	dir := t.TempDir()
	for name, size := range map[string]int{"a": 10, "sub/b": 32, "sub/deeper/c": 100} {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(dir, "sub/deeper/c"), filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if got := dirSize(dir); got != 142 {
		t.Fatalf("dirSize = %d, want 142", got)
	}
	if got := dirSize(filepath.Join(dir, "missing")); got != 0 {
		t.Fatalf("dirSize of a missing directory = %d, want 0", got)
	}
}

// The admin listener keeps answering after the serve context ends, until stop
// runs, so probes answer while the Git listener drains.
func TestStartAdminOutlivesContext(t *testing.T) {
	var ready atomic.Bool
	addr := freeAddr(t)
	ctx, cancel := context.WithCancel(t.Context())
	start, err := startAdmin(ctx, addr, adminHandler(&ready, metrics.NewRegistry()), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	stop := sync.OnceFunc(start)
	t.Cleanup(stop)
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	livez := func() int {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+"/livez", nil)
		resp, err := client.Do(req)
		if err != nil {
			return 0
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	cancel()
	for deadline := time.Now().Add(200 * time.Millisecond); ; time.Sleep(20 * time.Millisecond) {
		if code := livez(); code != http.StatusOK {
			t.Fatalf("/livez = %d after the context ended, want 200", code)
		}
		if time.Now().After(deadline) {
			break
		}
	}
	stop()
	if code := livez(); code != 0 {
		t.Fatalf("/livez = %d after stop, want no listener", code)
	}
}
