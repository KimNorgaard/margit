package main

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json/v2"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/internal/metrics"
)

const (
	poolMetric        = "margit_forge_db_connections_max"
	transactionMetric = "margit_forge_db_transaction_duration_seconds"
)

// startWithMetrics is startForge with a metrics listener, and also returns its URL.
func startWithMetrics(t *testing.T, args ...string) (base, admin string) {
	t.Helper()
	base, admin, _ = startStoppable(t, args...)
	return base, admin
}

// startStoppable is startWithMetrics with a function that asks serve to stop.
func startStoppable(t *testing.T, args ...string) (base, admin string, cancel func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	logs, stderr := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := run(ctx, append([]string{"serve", "-listen=127.0.0.1:0", "-admin-listen=127.0.0.1:0"}, args...), io.Discard, stderr)
		_ = stderr.Close()
		done <- err
	}()
	br := bufio.NewReader(logs)
	addrs := map[string]string{}
	for range 2 {
		line, err := br.ReadString('\n')
		if err != nil {
			cancel()
			t.Fatalf("no log line: %v, serve: %v", err, <-done)
		}
		var l struct {
			Msg  string `json:"msg"`
			Addr string `json:"addr"`
		}
		if err := json.Unmarshal([]byte(line), &l); err != nil {
			t.Fatal(err)
		}
		addrs[l.Msg] = "http://" + l.Addr
	}
	go func() { _, _ = io.Copy(io.Discard, br) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("serve: %v", err)
		}
	})
	return addrs["serving"], addrs["serving metrics"], cancel
}

func send(t *testing.T, method, url string) (status int, body string) {
	t.Helper()
	status, body, err := trySend(t.Context(), method, url)
	if err != nil {
		t.Fatal(err)
	}
	return status, body
}

// trySend is send for a goroutine, which can't end the test. It returns within 10 seconds.
func trySend(ctx context.Context, method, url string) (status int, body string, err error) {
	req, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		return 0, "", err
	}
	hc := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := hc.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), err
}

// scrape returns the metrics at the URL admin.
func scrape(t *testing.T, admin string) string {
	t.Helper()
	status, body := send(t, http.MethodGet, admin+metricsPath)
	if status != http.StatusOK {
		t.Fatalf("scrape: status %d: %s", status, body)
	}
	return body
}

func wantLines(t *testing.T, name, body string, lines ...string) {
	t.Helper()
	for _, l := range lines {
		if !strings.Contains("\n"+body, "\n"+l+"\n") {
			t.Errorf("%s: no line %q in\n%s", name, l, body)
		}
	}
}

// wantOrgPage checks that metricsPath on the public listener is the page of the
// organization "metrics" of orgStorage.
func wantOrgPage(t *testing.T, base string) {
	t.Helper()
	status, body := send(t, http.MethodGet, base+metricsPath)
	if status != http.StatusOK || !strings.Contains(body, `href="/metrics/app"`) || strings.Contains(body, "margit_forge_") {
		t.Errorf("the public listener: status %d, want the page of the organization:\n%s", status, body)
	}
}

func TestMetricsRoutes(t *testing.T) {
	base, admin := startWithMetrics(t, "-storage-url="+orgStorage(t, "metrics"))
	for _, tt := range []struct {
		method, path string
		status       int
	}{
		{http.MethodGet, metricsPath, http.StatusOK},
		{http.MethodHead, metricsPath, http.StatusOK},
		{http.MethodPost, metricsPath, http.StatusMethodNotAllowed},
		{http.MethodGet, "/", http.StatusNotFound},
		{http.MethodGet, "//metrics", http.StatusNotFound},
		{http.MethodGet, "/metrics/", http.StatusNotFound},
		{http.MethodGet, "/livez", http.StatusNotFound},
		{http.MethodGet, "/acme/app", http.StatusNotFound},
		{http.MethodGet, pulls.PathPrefix + "repos/acme/app/pulls", http.StatusNotFound},
		{http.MethodGet, "/debug/pprof/", http.StatusNotFound},
	} {
		if status, _ := send(t, tt.method, admin+tt.path); status != tt.status {
			t.Errorf("%s %s: status %d, want %d", tt.method, tt.path, status, tt.status)
		}
	}

	// Without a database there is nothing to say about one.
	body := scrape(t, admin)
	if !strings.Contains(body, "margit_forge_merge_request_duration_seconds") || strings.Contains(body, "margit_forge_db_") {
		t.Errorf("without a database:\n%s", body)
	}
	wantLines(t, "tracing disabled", body,
		`margit_trace_spans_dropped_total{reason="active_limit"} 0`,
		`margit_trace_spans_dropped_total{reason="span_limit"} 0`,
		`margit_trace_spans_dropped_total{reason="sealed"} 0`,
		`margit_trace_spans_dropped_total{reason="queue_full"} 0`)
	wantOrgPage(t, base)
}

// Without the flag, the forge logs one address, and its public listener has no metrics.
func TestMetricsOff(t *testing.T) {
	base, stop := startForge(t, []string{"-storage-url=" + orgStorage(t, "metrics")})
	wantOrgPage(t, base)
	if log := stop(); strings.Contains(log, "serving metrics") {
		t.Errorf("a metrics listener without the flag:\n%s", log)
	}
}

func TestMetricsAddressInUse(t *testing.T) {
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var log strings.Builder
	err = run(ctx, []string{"serve", "-listen=127.0.0.1:0", "-storage-url=https://git.example.com", "-admin-listen=" + ln.Addr().String()}, io.Discard, &log)
	if err == nil || log.Len() != 0 {
		t.Errorf("got %v and the log %q, want an error before anything is served", err, log.String())
	}
}

func TestMetricsListenerFails(t *testing.T) {
	listen := func() net.Listener {
		ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		return ln
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	public, admin := listen(), listen()
	served := make(chan error, 1)
	go func() { served <- serveHTTP(ctx, public, http.NotFoundHandler()) }()

	logs, w := io.Pipe()
	stop := serveMetrics(ctx, admin, metrics.NewRegistry(), slog.New(slog.NewTextHandler(w, nil)))
	_ = admin.Close()
	if line, err := bufio.NewReader(logs).ReadString('\n'); err != nil || !strings.Contains(line, "metrics listener") {
		t.Errorf("got the log line %q, %v", line, err)
	}
	stop()
	if status, _ := send(t, http.MethodGet, "http://"+public.Addr().String()); status != http.StatusNotFound {
		t.Errorf("the public listener: status %d, want 404", status)
	}
	cancel()
	if err := <-served; err != nil {
		t.Errorf("serveHTTP: %v", err)
	}
}

// The metrics stay up while the public listener waits for a running request.
func TestMetricsDuringShutdown(t *testing.T) {
	arrived, release := make(chan struct{}, 1), make(chan struct{})
	storage := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		select {
		case arrived <- struct{}{}:
		default:
		}
		<-release
		w.WriteHeader(http.StatusNotFound)
	}))
	defer storage.Close()
	unblock := sync.OnceFunc(func() { close(release) })
	old := http.DefaultTransport
	http.DefaultTransport = storage.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = old })

	base, admin, cancel := startStoppable(t, "-storage-url="+storage.URL)
	defer unblock() // A failed scrape must not hang the test.
	answered := make(chan error, 1)
	go func() {
		_, _, err := trySend(t.Context(), http.MethodGet, base+"/acme")
		answered <- err
	}()
	select {
	case <-arrived:
	case err := <-answered:
		t.Fatalf("the request ended before it reached storage: %v", err)
	}
	cancel()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", strings.TrimPrefix(base, "http://"))
		if err != nil {
			break
		}
		_ = conn.Close()
		if time.Now().After(deadline) {
			t.Fatal("the public listener is still open")
		}
	}
	scrape(t, admin)
	unblock()
	if err := <-answered; err != nil {
		t.Errorf("the running request: %v", err)
	}
}

// A scrape works with a database that refuses every sign-in, and opens no connection.
func TestMetricsWithoutReachableDatabase(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	connected := make(chan struct{}, 100)
	file := listenDatabase(t, func(conn net.Conn) {
		connected <- struct{}{}
		refuseSignIn(conn)
	})
	_, admin := startWithMetrics(t, append(flags(authArgs(t, newIdP(t).URL)), "-storage-url=https://git.example.com", "-database-dsn-file="+file)...)
	for range 3 {
		wantLines(t, "scrape", scrape(t, admin), poolMetric+" 10", "margit_forge_db_connections_open 0")
	}
	if n := len(connected); n != 0 {
		t.Errorf("the scrapes opened %d connections", n)
	}

	// The same pool, through the observers.
	store, err := openProfiles(profileConfig{dsnFile: file})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.db.Close() }()
	reg := metrics.NewRegistry()
	var m forgeMetrics
	m.observeDatabase(reg, store.db)
	ctx := m.background(t.Context())
	if err := collabdb.Read(ctx, store.db, func(*sql.Tx) error { return nil }); err == nil {
		t.Error("a read succeeded")
	}
	body := render(t, reg)
	wantLines(t, "lost database", body, transactionMetric+`_count{operation="read",result="error"} 1`)
	if strings.Contains(body, "sentinel") || strings.Contains(body, "127.0.0.1") {
		t.Errorf("the metrics show the DSN or the server's error:\n%s", body)
	}
}

func render(t *testing.T, reg *metrics.Registry) string {
	t.Helper()
	var b strings.Builder
	if _, err := reg.WriteTo(&b); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// Every connection of the pool hangs in its sign-in, and one more read waits in vain.
func TestMetricsExhaustedPool(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	connected := make(chan struct{}, profileMaxConns+1)
	store, err := openProfiles(profileConfig{dsnFile: listenDatabase(t, func(conn net.Conn) {
		connected <- struct{}{}
		_, _ = io.Copy(io.Discard, conn)
		_ = conn.Close()
	})})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.db.Close() }()
	reg := metrics.NewRegistry()
	var m forgeMetrics
	m.observeDatabase(reg, store.db)
	ctx, cancel := context.WithCancel(m.background(t.Context()))
	defer cancel()
	read := func(ctx context.Context) { _ = collabdb.Read(ctx, store.db, func(*sql.Tx) error { return nil }) }
	done := make(chan struct{})
	for range profileMaxConns {
		go func() {
			read(ctx)
			done <- struct{}{}
		}()
	}
	for range profileMaxConns {
		<-connected
	}
	wait, stop := context.WithTimeout(ctx, 50*time.Millisecond)
	defer stop()
	read(wait)

	body := render(t, reg)
	wantLines(t, "exhausted", body,
		poolMetric+" 10", "margit_forge_db_connections_open 10", "margit_forge_db_connections_in_use 10", "margit_forge_db_connections_idle 0",
		"margit_forge_db_connection_waits_total 1", transactionMetric+`_count{operation="read",result="timeout"} 1`)
	if strings.Contains(body, "margit_forge_db_connection_wait_seconds_total 0\n") {
		t.Errorf("the wait took no time:\n%s", body)
	}
	if len(connected) != 0 {
		t.Error("the scrape opened a connection")
	}
	cancel()
	for range profileMaxConns {
		<-done
	}
}

// The whole output after a merge, its recovery, a retry and a refusal, through serve.
func TestMetricsOutput(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	_, file := newTestDatabase(t)
	if out, err := runDatabase(t, "bootstrap", "-database-dsn-file="+file); err != nil {
		t.Fatal(out)
	}
	srv := httptest.NewTLSServer(&lostMergeStorage{t: t, rest: &registerStorage{t: t, registered: map[any]map[string]any{}}})
	defer srv.Close()
	opts, got := traceCollector(t, false)
	base, admin := startWithMetrics(t, append(append(flags(authArgs(t, newIdP(t).URL)), opts...), "-storage-url="+srv.URL, "-database-dsn-file="+file,
		"-reviewer-secret-file="+writeFile(t, keyText(4)), "-forge-credential-file="+writeFile(t, "forge:"+keyText(5)),
		"-recover-merges", "-api-merges")...)

	post := func(path, key, body string, want int) string {
		t.Helper()
		status, text := sendAPI(t, base, apiRequest{
			method: http.MethodPost, path: path, tok: registerToken, body: body,
			header: map[string]string{"Idempotency-Key": key, "Margit-Write-Intent": pulls.WriteIntent(csrfKey, testAccount, reviewerRepo)},
		})
		if status != want {
			t.Fatalf("%s: status %d, want %d: %s", path, status, want, text)
		}
		return text
	}
	var pr struct {
		ID      string `json:"id"`
		Version struct {
			ID string `json:"id"`
		} `json:"version"`
	}
	opened := post("/pulls", "open", `{"title":"Add search","source_ref":"refs/heads/topic","target_ref":"refs/heads/main"}`, http.StatusCreated)
	if err := json.Unmarshal([]byte(opened), &pr); err != nil {
		t.Fatal(err)
	}
	path, body := "/pulls/"+pr.ID+"/merge", `{"version_id":"`+pr.Version.ID+`"}`
	post(path, "merge", body, http.StatusServiceUnavailable)
	const settled = `margit_forge_merge_duration_seconds_count{result="committed"} 1`
	for deadline := time.Now().Add(30 * time.Second); !strings.Contains(scrape(t, admin), settled); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("recovery settled no merge:\n%s", scrape(t, admin))
		}
	}
	post(path, "merge", body, http.StatusOK)
	post(path, "another", body, http.StatusConflict)

	out := scrape(t, admin)
	wantLines(t, "merges", out, settled,
		`margit_trace_spans_dropped_total{reason="queue_full"} 0`,
		`margit_forge_merge_request_duration_seconds_count{result="pending"} 1`,
		`margit_forge_merge_request_duration_seconds_count{result="replayed"} 1`,
		`margit_forge_merge_request_duration_seconds_count{result="conflict"} 1`)
	for _, want := range []string{`{operation="read",result="ok"}`, `{operation="write",result="ok"}`} {
		if !strings.Contains(out, transactionMetric+"_count"+want) {
			t.Errorf("no transactions with %s in\n%s", want, out)
		}
	}

	hidden := []string{"acme", "topic", "Add search", pr.ID, pr.Version.ID, testAccount, reviewerRepo, "127.0.0.1", "postgres", "SELECT", "margit_collaboration"}
	for _, root := range []string{"forge.request", "forge.merge", "forge.merge", "forge.merge"} {
		b := wantTrace(t, got, root)
		if !strings.Contains(b, "storage.call") || !strings.Contains(b, "postgres.transaction") {
			t.Error("missing calls in trace")
		}
		b = strings.ReplaceAll(b, "postgres.transaction", "")
		if slices.ContainsFunc(hidden, func(s string) bool { return strings.Contains(b, s) }) {
			t.Error("private data in trace")
		}
	}
	if i := slices.IndexFunc(hidden, func(s string) bool { return strings.Contains(out, s) }); i >= 0 {
		t.Errorf("the metrics show %q:\n%s", hidden[i], out)
	}
}
