package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/gitexec"
	"github.com/KimNorgaard/margit/internal/signing"
)

var (
	keyDir      = filepath.Join("..", "..", "internal", "signing", "testdata", "valid")
	tokenKeyDir = filepath.Join("testdata", "token-keys")
)

// TestMain lets serve run the test binary as its pre-receive hook and its
// git-sandbox subcommand.
func TestMain(m *testing.M) {
	if len(os.Args) == 3 && os.Args[1] == "hook" && os.Args[2] == "pre-receive" || len(os.Args) > 1 && os.Args[1] == "git-sandbox" {
		main()
	}

	// The crash tests run serve in a process they can kill.
	if len(os.Args) > 1 && os.Args[1] == "serve" {
		main()
		return
	}
	if len(os.Args) > 1 && crashCommands[os.Args[1]] != nil {
		if err := crashCommands[os.Args[1]](os.Args[2:]); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			os.Exit(1) //nolint:forbidigo // The test binary is the command here.
		}
		return
	}
	m.Run()
}

// crashCommands are what the crash tests run in a process of its own besides
// serve. They exist only with the e2e tag.
var crashCommands = map[string]func(args []string) error{}

// trustedIDs returns the key IDs of the test keys in keyDir.
func trustedIDs(t *testing.T) []string {
	t.Helper()
	s, err := signing.LoadSigner(keyDir)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, 2)
	for _, k := range s.PublicKeys() {
		ids = append(ids, signing.KeyID(k))
	}
	return ids
}

// isolate keeps the AWS and Google SDKs away from the machine's own
// credentials, files and metadata servers.
func isolate(t *testing.T) {
	t.Helper()
	missing := filepath.Join(t.TempDir(), "missing")
	t.Setenv("AWS_ACCESS_KEY_ID", "margit")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "margit-secret")
	t.Setenv("AWS_SESSION_TOKEN", "")
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_CONFIG_FILE", missing)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", missing)
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", missing)
}

// freeAddr returns a local address that nothing listens on.
func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

// countingServer answers every request with status and counts them.
func countingServer(t *testing.T, status int) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var n atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n.Add(1)
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

func TestRunUsage(t *testing.T) {
	isolate(t)
	ids := strings.Join(trustedIDs(t), ",")
	// A case that wrongly passes validation fails fast on this endpoint.
	base := []string{"-store=s3", "-bucket=b", "-signing-key-dir=" + keyDir, "-token-key-dir=" + tokenKeyDir, "-cache-dir=" + t.TempDir(), "-trusted-key-ids=" + ids, "-s3-endpoint=http://127.0.0.1:1"}
	without := func(prefix string) []string {
		var out []string
		for _, a := range base {
			if !strings.HasPrefix(a, prefix) {
				out = append(out, a)
			}
		}
		return out
	}
	gcs := []string{"-store=gcs", "-bucket=b", "-signing-key-dir=" + keyDir, "-token-key-dir=" + tokenKeyDir, "-cache-dir=" + t.TempDir(), "-trusted-key-ids=" + ids}
	serve := func(args ...string) []string { return append([]string{"serve", "-admin-listen=127.0.0.1:0"}, args...) }

	tests := map[string][]string{
		"no command":             nil,
		"unknown command":        {"bogus"},
		"version with argument":  {"version", "x"},
		"unknown flag":           serve(append(base, "-nope")...),
		"missing store":          serve(without("-store")...),
		"missing bucket":         serve(without("-bucket")...),
		"missing key dir":        serve(without("-signing-key-dir")...),
		"missing trusted":        serve(without("-trusted-key-ids")...),
		"missing token key dir":  serve(without("-token-key-dir")...),
		"unknown store":          serve(append(without("-store"), "-store=azure")...),
		"uppercase key ID":       serve(append(base, "-trusted-key-ids="+strings.ToUpper(ids))...),
		"short key ID":           serve(append(base, "-trusted-key-ids=abc")...),
		"short revoked key ID":   serve(append(base, "-revoked-key-ids=abc")...),
		"trusted and revoked":    serve(append(base, "-revoked-key-ids="+trustedIDs(t)[0])...),
		"s3 endpoint with gcs":   serve(append(gcs, "-s3-endpoint=http://127.0.0.1:1")...),
		"s3 path style with gcs": serve(append(gcs, "-s3-path-style=false")...),
		"argument after flags":   serve(append(base, "-s3-path-style", "false")...),
		"no push slots":          serve(append(base, "-max-pushes=0")...),
		"no read slots":          serve(append(base, "-max-reads=0")...),
		"no sweep workers":       serve(append(base, "-sweep-workers=0")...),
		"no compactions":         serve(append(base, "-max-compactions=0")...),
		"negative cache budget":  serve(append(base, "-cache-max-bytes=-1")...),
		"git CPU below 1s":       serve(append(base, "-git-max-cpu=500ms")...),
		"no git memory":          serve(append(base, "-git-max-memory=0")...),
		"empty marker file flag": serve(append(base, "-review-markers-file=")...),
		"empty client file flag": serve(append(base, "-forge-clients-file=")...),
		"key without command":    {"key"},
		"key unknown command":    {"key", "rotate"},
		"key revoke no flags":    {"key", "revoke"},
		"key revoke argument":    keyRevoke(t, "x"),
		"key revoke no before":   keyRevoke(t, "-before="),
		"key revoke bad before":  keyRevoke(t, "-before=yesterday"),
		"key revoke short ID":    keyRevoke(t, "-key-ids=abc"),
		"key revoke untrusted":   keyRevoke(t, "-key-ids="+strings.Repeat("d", 96)),
		"key revoke both lists":  keyRevoke(t, "-revoked-key-ids="+trustedIDs(t)[0]),
		"key revoke s3 with gcs": keyRevoke(t, "-store=gcs"),
	}
	for name, args := range tests {
		t.Run(name, func(t *testing.T) {
			err := run(t.Context(), args, io.Discard, io.Discard)
			if !errors.Is(err, errUsage) {
				t.Fatalf("run(%q) = %v, want errUsage", args, err)
			}
		})
	}
}

func TestParseFlagsRevoked(t *testing.T) {
	revoked := []string{strings.Repeat("a", 96), strings.Repeat("b", 96)}
	args := []string{
		"-store=s3", "-bucket=b", "-signing-key-dir=" + keyDir, "-token-key-dir=" + tokenKeyDir,
		"-trusted-key-ids=" + strings.Join(trustedIDs(t), ","), "-revoked-key-ids=" + strings.Join(revoked, ","),
	}
	c, err := parseFlags(args, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(c.revoked, revoked) {
		t.Errorf("revoked = %q, want %q", c.revoked, revoked)
	}
	c, err = parseFlags(args[:len(args)-1], io.Discard)
	if err != nil || c.revoked != nil {
		t.Errorf("without the flag: revoked = %q, %v, want none", c.revoked, err)
	}
}

func TestMaxPushesFlag(t *testing.T) {
	isolate(t)
	base := []string{"-store=s3", "-bucket=b", "-signing-key-dir=" + keyDir, "-token-key-dir=" + tokenKeyDir, "-cache-dir=" + t.TempDir(), "-trusted-key-ids=" + strings.Join(trustedIDs(t), ",")}
	for _, tc := range []struct {
		args []string
		want int
	}{{base, 4}, {append(base, "-max-pushes=2"), 2}} {
		c, err := parseFlags(tc.args, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		if c.maxPushes != tc.want {
			t.Errorf("parseFlags(%q).maxPushes = %d, want %d", tc.args, c.maxPushes, tc.want)
		}
	}
}

func TestMaxReadsFlag(t *testing.T) {
	isolate(t)
	base := []string{"-store=s3", "-bucket=b", "-signing-key-dir=" + keyDir, "-token-key-dir=" + tokenKeyDir, "-cache-dir=" + t.TempDir(), "-trusted-key-ids=" + strings.Join(trustedIDs(t), ",")}
	for _, tc := range []struct {
		args []string
		want int
	}{{base, 16}, {append(base, "-max-reads=2"), 2}} {
		c, err := parseFlags(tc.args, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		if c.maxReads != tc.want {
			t.Errorf("parseFlags(%q).maxReads = %d, want %d", tc.args, c.maxReads, tc.want)
		}
	}
}

func TestSweepWorkersFlag(t *testing.T) {
	isolate(t)
	base := []string{"-store=s3", "-bucket=b", "-signing-key-dir=" + keyDir, "-token-key-dir=" + tokenKeyDir, "-cache-dir=" + t.TempDir(), "-trusted-key-ids=" + strings.Join(trustedIDs(t), ",")}
	for _, tc := range []struct {
		args []string
		want int
	}{{base, 16}, {append(base, "-sweep-workers=2"), 2}} {
		c, err := parseFlags(tc.args, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		if c.sweepWorkers != tc.want {
			t.Errorf("parseFlags(%q).sweepWorkers = %d, want %d", tc.args, c.sweepWorkers, tc.want)
		}
	}
}

func TestMaxCompactionsFlag(t *testing.T) {
	isolate(t)
	base := []string{"-store=s3", "-bucket=b", "-signing-key-dir=" + keyDir, "-token-key-dir=" + tokenKeyDir, "-cache-dir=" + t.TempDir(), "-trusted-key-ids=" + strings.Join(trustedIDs(t), ",")}
	for _, tc := range []struct {
		args []string
		want int
	}{{base, 2}, {append(base, "-max-compactions=3"), 3}} {
		c, err := parseFlags(tc.args, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		if c.compactions != tc.want {
			t.Errorf("parseFlags(%q).compactions = %d, want %d", tc.args, c.compactions, tc.want)
		}
	}
}

func TestCacheMaxBytesFlag(t *testing.T) {
	isolate(t)
	base := []string{"-store=s3", "-bucket=b", "-signing-key-dir=" + keyDir, "-token-key-dir=" + tokenKeyDir, "-cache-dir=" + t.TempDir(), "-trusted-key-ids=" + strings.Join(trustedIDs(t), ",")}
	for _, tc := range []struct {
		args []string
		want int64
	}{{base, 0}, {append(base, "-cache-max-bytes=1073741824"), 1 << 30}} {
		c, err := parseFlags(tc.args, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		if c.cacheMax != tc.want {
			t.Errorf("parseFlags(%q).cacheMax = %d, want %d", tc.args, c.cacheMax, tc.want)
		}
	}
}

func TestGitLimitFlags(t *testing.T) {
	isolate(t)
	base := []string{"-store=s3", "-bucket=b", "-signing-key-dir=" + keyDir, "-token-key-dir=" + tokenKeyDir, "-cache-dir=" + t.TempDir(), "-trusted-key-ids=" + strings.Join(trustedIDs(t), ",")}
	for _, tc := range []struct {
		args   []string
		cpu    time.Duration
		memory uint64
	}{{base, time.Hour, 4 << 30}, {append(base, "-git-max-cpu=90s", "-git-max-memory=1073741824"), 90 * time.Second, 1 << 30}} {
		c, err := parseFlags(tc.args, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		if c.git.maxCPU != tc.cpu || c.git.maxMemory != tc.memory {
			t.Errorf("parseFlags(%q) git limits = %v, %d, want %v, %d", tc.args, c.git.maxCPU, c.git.maxMemory, tc.cpu, tc.memory)
		}
	}
}

// TestProbeSandbox checks that serve refuses to start when the sandbox fails,
// and that the error names the failing step.
func TestProbeSandbox(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := probeSandbox(t.Context(), &gitexec.Runner{Exe: exe, MaxCPU: time.Minute, MaxMemory: 1 << 30}); err != nil {
		t.Fatalf("probe with the real sandbox: %v", err)
	}

	failing := filepath.Join(t.TempDir(), "margit-store")
	if err := os.WriteFile(failing, []byte("#!/bin/sh\necho 'git-sandbox: landlock: unavailable' >&2\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	err = probeSandbox(t.Context(), &gitexec.Runner{Exe: failing, MaxCPU: time.Minute, MaxMemory: 1 << 30})
	if err == nil || !strings.Contains(err.Error(), "landlock: unavailable") {
		t.Fatalf("probe = %v, want the failing step", err)
	}
}

// The subcommand's own failure must not exit with a status that git uses for an
// answer, such as 1 from git merge-base --is-ancestor.
func TestGitSandboxExitStatus(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), os.Args[0], "git-sandbox", "-max-cpu", "60", "-max-memory", "1073741824", "--", filepath.Join(t.TempDir(), "missing"))
	out, err := cmd.CombinedOutput()
	if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != gitexec.SandboxFailed || !strings.HasPrefix(string(out), "git-sandbox: ") {
		t.Fatalf("git-sandbox = %v: %s, want status %d", err, out, gitexec.SandboxFailed)
	}
}

// keyRevoke returns valid key revoke arguments that revoke the key ID
// cccc..., with extra appended.
func keyRevoke(t *testing.T, extra ...string) []string {
	t.Helper()
	other := strings.Repeat("c", 96)
	return append([]string{
		"key", "revoke", "-store=s3", "-bucket=b", "-s3-endpoint=http://127.0.0.1:1", "-signing-key-dir=" + keyDir,
		"-key-ids=" + other, "-before=2026-12-01T00:00:00Z", "-trusted-key-ids=" + strings.Join(append(trustedIDs(t), other), ","),
	}, extra...)
}

// The signing keys that would sign the endorsements can't be the ones revoked,
// and must be trusted. Both fail before the store sees a request.
func TestKeyRevokeOwnKey(t *testing.T) {
	isolate(t)
	srv, n := countingServer(t, http.StatusOK)
	own := trustedIDs(t)
	other := strings.Repeat("c", 96)
	for name, args := range map[string][]string{
		"revokes own key":   {"-key-ids=" + own[0], "-trusted-key-ids=" + strings.Join(own, ",")},
		"own key untrusted": {"-key-ids=" + other, "-trusted-key-ids=" + other},
	} {
		t.Run(name, func(t *testing.T) {
			args := append([]string{
				"key", "revoke", "-store=s3", "-bucket=b", "-s3-endpoint=" + srv.URL, "-s3-path-style",
				"-signing-key-dir=" + keyDir, "-before=2026-12-01T00:00:00Z",
			}, args...)
			err := run(t.Context(), args, io.Discard, io.Discard)
			if err == nil || errors.Is(err, errUsage) || !strings.Contains(err.Error(), "-signing-key-dir") {
				t.Fatalf("run = %v, want a signing key error", err)
			}
		})
	}
	if n.Load() != 0 {
		t.Fatalf("%d store requests before the key check failed", n.Load())
	}
}

func TestRunVersion(t *testing.T) {
	var out strings.Builder
	if err := run(t.Context(), []string{"version"}, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.String(), "margit-store ") {
		t.Fatalf("output %q", out.String())
	}
}

func TestServeUntrustedOwnKey(t *testing.T) {
	isolate(t)
	srv, n := countingServer(t, http.StatusOK)
	ids := trustedIDs(t)
	args := []string{
		"serve", "-admin-listen=127.0.0.1:0", "-store=s3", "-bucket=b", "-signing-key-dir=" + keyDir, "-token-key-dir=" + tokenKeyDir, "-cache-dir=" + t.TempDir(),
		"-trusted-key-ids=" + ids[0] + "," + strings.Repeat("a", 96), "-s3-endpoint=" + srv.URL, "-s3-path-style",
	}

	err := run(t.Context(), args, io.Discard, io.Discard)
	if err == nil || errors.Is(err, errUsage) || !strings.Contains(err.Error(), "trusted") {
		t.Fatalf("run = %v, want an untrusted key error", err)
	}
	if n.Load() != 0 {
		t.Fatalf("%d store requests before the trust check failed", n.Load())
	}
}

// A bad token key fails before the store sees a request.
func TestServeShortTokenKey(t *testing.T) {
	isolate(t)
	srv, n := countingServer(t, http.StatusOK)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "k"), []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{
		"serve", "-admin-listen=127.0.0.1:0", "-store=s3", "-bucket=b", "-signing-key-dir=" + keyDir, "-token-key-dir=" + dir, "-cache-dir=" + t.TempDir(),
		"-trusted-key-ids=" + strings.Join(trustedIDs(t), ","), "-s3-endpoint=" + srv.URL, "-s3-path-style",
	}

	err := run(t.Context(), args, io.Discard, io.Discard)
	if !errors.Is(err, token.ErrInvalid) {
		t.Fatalf("run = %v, want token.ErrInvalid", err)
	}
	if n.Load() != 0 {
		t.Fatalf("%d store requests before the token key check failed", n.Load())
	}
}

func TestReviewMarkersFlag(t *testing.T) {
	args := []string{
		"-store=s3", "-bucket=b", "-signing-key-dir=" + keyDir, "-token-key-dir=" + tokenKeyDir,
		"-trusted-key-ids=" + strings.Join(trustedIDs(t), ","),
	}
	c, err := parseFlags(args, io.Discard)
	if err != nil || c.reviewMarkers != nil {
		t.Errorf("without the flag: markers = %v, %v, want none", c.reviewMarkers, err)
	}

	p := filepath.Join(t.TempDir(), "markers.json")
	if err := os.WriteFile(p, []byte(`{"`+markerRepo+`": "initial-`+markerULID+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err = parseFlags(append(args, "-review-markers-file="+p), io.Discard)
	if err != nil || len(c.reviewMarkers) != 1 || c.reviewMarkers[markerRepo] != "initial-"+markerULID {
		t.Errorf("markers = %v, %v, want the one in the file", c.reviewMarkers, err)
	}
}

// A bad marker file fails before the store sees a request.
func TestServeBadReviewMarkers(t *testing.T) {
	isolate(t)
	srv, n := countingServer(t, http.StatusOK)
	dir := t.TempDir()
	file := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	good := `{"` + markerRepo + `": "initial-` + markerULID + `"}`
	for name, tc := range map[string]struct {
		path string
		want string
	}{
		"missing":   {filepath.Join(dir, "missing"), "read -review-markers-file"},
		"directory": {dir, "cannot read -review-markers-file"},
		"too large": {file("large", good+strings.Repeat(" ", maxReviewMarkers)), "over 1048576 bytes"},
		"malformed": {file("malformed", `{"`+markerRepo+`": "initial-"}`), errReviewMarkers.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			err := run(t.Context(), []string{
				"serve", "-admin-listen=127.0.0.1:0", "-store=s3", "-bucket=b", "-signing-key-dir=" + keyDir, "-token-key-dir=" + tokenKeyDir, "-cache-dir=" + t.TempDir(),
				"-trusted-key-ids=" + strings.Join(trustedIDs(t), ","), "-s3-endpoint=" + srv.URL, "-s3-path-style", "-review-markers-file=" + tc.path,
			}, io.Discard, io.Discard)
			if err == nil || errors.Is(err, errUsage) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("run = %v, want an error with %q", err, tc.want)
			}
		})
	}
	if n.Load() != 0 {
		t.Fatalf("%d store requests before the marker file check failed", n.Load())
	}
}

func TestServeProbeFailure(t *testing.T) {
	isolate(t)
	srv, n := countingServer(t, http.StatusInternalServerError)
	args := []string{
		"serve", "-admin-listen=127.0.0.1:0", "-store=s3", "-bucket=b", "-signing-key-dir=" + keyDir, "-token-key-dir=" + tokenKeyDir, "-cache-dir=" + t.TempDir(),
		"-trusted-key-ids=" + strings.Join(trustedIDs(t), ","), "-s3-endpoint=" + srv.URL, "-s3-path-style",
	}

	err := run(t.Context(), args, io.Discard, io.Discard)
	if err == nil || errors.Is(err, errUsage) || !strings.Contains(err.Error(), "probe") {
		t.Fatalf("run = %v, want a probe error", err)
	}
	if n.Load() == 0 {
		t.Fatal("no request reached -s3-endpoint")
	}
}

func TestServeGCSCredentials(t *testing.T) {
	isolate(t)
	args := []string{
		"serve", "-admin-listen=127.0.0.1:0", "-store=gcs", "-bucket=b", "-signing-key-dir=" + keyDir, "-token-key-dir=" + tokenKeyDir, "-cache-dir=" + t.TempDir(),
		"-trusted-key-ids=" + strings.Join(trustedIDs(t), ","),
	}

	err := run(t.Context(), args, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "gcs credentials") {
		t.Fatalf("run = %v, want a gcs credentials error", err)
	}
}

func TestServeHTTPWaitsForRequests(t *testing.T) {
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		w.WriteHeader(http.StatusTeapot)
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- serveHTTP(ctx, ln, h) }()

	resp := make(chan int, 1)
	go func() {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+ln.Addr().String(), nil)
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			resp <- 0
			return
		}
		_ = r.Body.Close()
		resp <- r.StatusCode
	}()
	<-started
	cancel()
	select {
	case err := <-done:
		t.Fatalf("serveHTTP returned %v while a request was running", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if code := <-resp; code != http.StatusTeapot {
		t.Fatalf("status %d, want %d", code, http.StatusTeapot)
	}
	if err := <-done; err != nil {
		t.Fatalf("serveHTTP = %v", err)
	}
}

// An idle keep-alive connection closes after idleTimeout.
func TestServeHTTPIdleTimeout(t *testing.T) {
	old := idleTimeout
	idleTimeout = 200 * time.Millisecond
	defer func() { idleTimeout = old }()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = serveHTTP(t.Context(), ln, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})) }()
	c, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if _, err := io.WriteString(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if err := c.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := br.ReadByte(); !errors.Is(err, io.EOF) {
		t.Fatalf("read on an idle connection = %v, want EOF", err)
	}
}

func TestServeCleansCache(t *testing.T) {
	isolate(t)
	srv, _ := countingServer(t, http.StatusInternalServerError)
	dir := t.TempDir()
	stale := filepath.Join(dir, "01JF8ZQ3V5X6Y7Z8A9B0C1D2E3.git", "HEAD")
	other := filepath.Join(dir, "notes.txt")
	for _, p := range []string{stale, other} {
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	args := []string{
		"serve", "-admin-listen=127.0.0.1:0", "-store=s3", "-bucket=b", "-signing-key-dir=" + keyDir, "-token-key-dir=" + tokenKeyDir, "-cache-dir=" + dir,
		"-trusted-key-ids=" + strings.Join(trustedIDs(t), ","), "-s3-endpoint=" + srv.URL, "-s3-path-style",
	}

	// The probe fails, after the cleanup.
	if err := run(t.Context(), args, io.Discard, io.Discard); err == nil {
		t.Fatal("run succeeded against a failing store")
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cached repository after startup: %v", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatalf("unrelated file after startup: %v", err)
	}
}

func TestPrepareCacheDir(t *testing.T) {
	target := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(target, runDir, "push-old")
	if err := os.MkdirAll(filepath.Dir(stale), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stale, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(filepath.Dir(link))

	// A relative path through a symlink comes back absolute and resolved.
	got, err := prepareCacheDir("link")
	if err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(target)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("prepareCacheDir = %s, want %s", got, want)
	}
	fi, err := os.Stat(filepath.Join(want, runDir))
	if err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("run directory: %v, %v", fi, err)
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("spool file from the last run: %v", err)
	}

	// A relative path without symlinks comes back absolute too.
	plain, err := prepareCacheDir("plain")
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(plain) {
		t.Fatalf("prepareCacheDir(plain) = %s, want an absolute path", plain)
	}
}

func TestGiteaStatusFlag(t *testing.T) {
	base := []string{"-store=s3", "-bucket=b", "-signing-key-dir=" + keyDir, "-token-key-dir=" + tokenKeyDir, "-trusted-key-ids=" + strings.Join(trustedIDs(t), ",")}
	for _, on := range []bool{false, true} {
		args := base
		if on {
			args = append(args, "-gitea-status")
		}
		c, err := parseFlags(args, io.Discard)
		if err != nil || c.giteaStatus != on {
			t.Fatalf("giteaStatus = %v, %v, want %v", c.giteaStatus, err, on)
		}
	}

	api := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	h := withAPI(http.NotFoundHandler(), api)
	for path, want := range map[string]int{
		"/api/v1/version": 204,
		"/api/v1/repos/acme/app/commits/abc/statuses": 204,
		"/api/v1/info/refs":                           404,
		"/api/v1.git/info/refs":                       404,
		"/api/v1/version.git/info/refs":               404,
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
		if w.Code != want {
			t.Errorf("%s reached the wrong handler", path)
		}
	}
}
