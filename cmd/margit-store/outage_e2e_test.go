//go:build e2e

package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/usecases/createorg"
	"github.com/KimNorgaard/margit/internal/usecases/createrepo"
	"github.com/KimNorgaard/margit/internal/wal"
)

// While the store is down, requests fail, nothing is committed and the pod
// stays ready, because one outage must not take every pod out of a Service.
// Once the store is back, the same pod works again.
func TestStoreOutage(t *testing.T) {
	isolate(t)
	bucket, store := newBucket(t)
	signer, err := signing.LoadSigner(keyDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := createorg.Create(t.Context(), store, audit.NewWriter(store, signer, time.Now), wal.Actor{}, "acme"); err != nil {
		t.Fatal(err)
	}
	if _, err := createrepo.Create(t.Context(), store, wal.NewWriter(store, guardFor(store, signer), signer, time.Now), wal.Actor{}, "acme", "app", nil); err != nil {
		t.Fatal(err)
	}
	backend, err := url.Parse(s3Endpoint())
	if err != nil {
		t.Fatal(err)
	}
	var down atomic.Bool
	rp := httputil.NewSingleHostReverseProxy(backend)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			panic(http.ErrAbortHandler)
		}
		rp.ServeHTTP(w, r)
	}))
	t.Cleanup(proxy.Close)

	admin := freeAddr(t)
	addr, _, _ := startPod(t, bucket, proxy.URL, "-cache-dir="+shortDir(t), "-admin-listen="+admin)
	var tok strings.Builder
	if err := run(t.Context(), tokenArgs(bucket, "issue", "-token-key-dir="+tokenKeyDir, "-key-id="+tokenKeyID(t), "-name=ci", "-scope=acme/*:write", "-ttl=1h"), &tok, io.Discard); err != nil {
		t.Fatal(err)
	}
	repo := "http://ci:" + strings.TrimSpace(tok.String()) + "@" + addr + "/acme/app.git"
	work := t.TempDir()
	must := func(args ...string) string {
		t.Helper()
		out, err := git(t, work, args...)
		if err != nil {
			t.Fatalf("git %s: %v\n%s", args[0], err, out)
		}
		return strings.TrimSpace(string(out))
	}
	must("init", "-q", "-b", "main")
	must("commit", "-q", "--allow-empty", "-m", "one")
	must("push", "-q", repo, "main")
	one := must("rev-parse", "HEAD")
	must("commit", "-q", "--allow-empty", "-m", "two")

	// The outage must also fail a read that the cache could answer.
	must("clone", "-q", repo, filepath.Join(t.TempDir(), "warm"))

	down.Store(true)
	for _, args := range [][]string{{"push", repo, "main"}, {"clone", repo, filepath.Join(t.TempDir(), "clone")}} {
		if out, err := git(t, work, args...); err == nil {
			t.Errorf("git %s succeeded without a store: %s", args[0], out)
		}
	}
	adminGet(t, admin, "/livez")
	adminGet(t, admin, "/readyz")

	down.Store(false)
	if got := must("ls-remote", repo, "refs/heads/main"); !strings.HasPrefix(got, one) {
		t.Errorf("main is %q after the outage, want %s", got, one)
	}
	must("push", "-q", repo, "main")
	if got, want := must("ls-remote", repo, "refs/heads/main"), must("rev-parse", "HEAD"); !strings.HasPrefix(got, want) {
		t.Errorf("main is %q after the push, want %s", got, want)
	}
}
