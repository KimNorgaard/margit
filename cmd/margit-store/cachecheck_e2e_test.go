//go:build e2e

package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/usecases/createorg"
	"github.com/KimNorgaard/margit/internal/usecases/createrepo"
	"github.com/KimNorgaard/margit/internal/wal"
)

// TestServeChecksCache changes a cached pack of a running pod. The pod finds
// it, counts it, and serves the repository again.
func TestServeChecksCache(t *testing.T) {
	old := cacheCheckEvery
	cacheCheckEvery = 100 * time.Millisecond
	t.Cleanup(func() { cacheCheckEvery = old })
	dir, admin := shortDir(t), freeAddr(t)
	addr, bucket, store, _, _ := startServe(t, "-admin-listen="+admin, "-cache-dir="+dir)
	if out := adminGet(t, admin, "/metrics"); !strings.Contains(out, "margit_cache_corrupt_total 0\n") {
		t.Fatalf("metrics lack margit_cache_corrupt_total 0:\n%s", out)
	}

	signer, err := signing.LoadSigner(keyDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := createorg.Create(t.Context(), store, audit.NewWriter(store, signer, time.Now), wal.Actor{}, "acme"); err != nil {
		t.Fatal(err)
	}
	if _, err := createrepo.Create(t.Context(), store, wal.NewWriter(store, guardFor(store, signer), signer, time.Now), wal.Actor{}, "acme", "widgets", nil); err != nil {
		t.Fatal(err)
	}
	var tok strings.Builder
	if err := run(t.Context(), tokenArgs(bucket, "issue", "-token-key-dir="+tokenKeyDir, "-key-id="+tokenKeyID(t), "-name=ci", "-scope=acme/*:write", "-ttl=1h"), &tok, io.Discard); err != nil {
		t.Fatal(err)
	}
	url := "http://ci:" + strings.TrimSpace(tok.String()) + "@" + addr + "/acme/widgets.git"
	work := t.TempDir()
	mustGit(t, work, "init", "-q")
	mustGit(t, work, "commit", "-q", "--allow-empty", "-m", "a")
	mustGit(t, work, "push", "-q", url, "HEAD:refs/heads/main")
	mustGit(t, work, "clone", "-q", url, "before")

	packs, err := filepath.Glob(filepath.Join(dir, "*.git", "objects", "pack", "*.pack"))
	if err != nil || len(packs) != 1 {
		t.Fatalf("cached packs %v, %v", packs, err)
	}
	b, err := os.ReadFile(packs[0])
	if err != nil {
		t.Fatal(err)
	}
	b[len(b)/2] ^= 1
	if err := os.WriteFile(packs[0], b, 0o600); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(adminGet(t, admin, "/metrics"), "margit_cache_corrupt_total 1\n"); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the changed pack wasn't counted")
		}
	}
	mustGit(t, work, "clone", "-q", url, "after")
	mustGit(t, filepath.Join(work, "after"), "fsck", "--full")
}
