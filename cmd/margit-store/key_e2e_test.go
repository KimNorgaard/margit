//go:build e2e

package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/eventbridge"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/usecases/createorg"
	"github.com/KimNorgaard/margit/internal/usecases/createrepo"
	"github.com/KimNorgaard/margit/internal/wal"
)

// A repository created with a key that is now revoked takes no push and
// delivers no events until key revoke endorses its first entry, because no
// reader can verify that entry before (ADR 0052).
func TestRevokeKey(t *testing.T) {
	got := make(chan struct{}, 10)
	recv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		got <- struct{}{}
	}))
	t.Cleanup(recv.Close)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "secret"), []byte("webhook secret only for testing!\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	config := `{"webhooks": [{"name": "tekton", "url": "` + recv.URL + `", "repos": ["acme/*"], "secret_file": "` + filepath.Join(dir, "secret") + `"}]}`
	if err := os.WriteFile(filepath.Join(dir, "webhooks.json"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}

	old := signingtest.NewSigner(t)
	oldIDs := make([]string, 0, 2)
	for _, k := range old.PublicKeys() {
		oldIDs = append(oldIDs, signing.KeyID(k))
	}
	addr, bucket, store, _, _ := startServe(t, "-public-url=https://git.example.com", "-webhooks="+filepath.Join(dir, "webhooks.json"),
		"-revoked-key-ids="+strings.Join(oldIDs, ","))
	if _, err := signing.Publish(t.Context(), store, old.PublicKeys()); err != nil {
		t.Fatal(err)
	}
	if _, err := createorg.Create(t.Context(), store, audit.NewWriter(store, old, time.Now), wal.Actor{}, "acme"); err != nil {
		t.Fatal(err)
	}
	repoID, err := createrepo.Create(t.Context(), store, wal.NewWriter(store, guardFor(store, old), old, time.Now), wal.Actor{}, "acme", "widgets", nil)
	if err != nil {
		t.Fatal(err)
	}

	var tok strings.Builder
	if err := run(t.Context(), tokenArgs(bucket, "issue", "-token-key-dir="+tokenKeyDir, "-key-id="+tokenKeyID(t), "-name=ci", "-scope=acme/*:write", "-ttl=1h"), &tok, io.Discard); err != nil {
		t.Fatal(err)
	}
	url := "http://ci:" + strings.TrimSpace(tok.String()) + "@" + addr + "/acme/widgets.git"
	work := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"commit", "-q", "--allow-empty", "-m", "a"}} {
		if out, err := git(t, work, args...); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	push := []string{"push", "-q", url, "HEAD:refs/heads/main"}
	if out, err := git(t, work, push...); err == nil {
		t.Fatalf("push to a repository whose head entry has no endorsement succeeded\n%s", out)
	}
	select {
	case <-got:
		t.Fatal("event delivered past an entry by a revoked key without an endorsement")
	case <-time.After(eventbridge.SweepEvery + 5*time.Second):
	}

	revoke := []string{
		"key", "revoke", "-store=s3", "-bucket=" + bucket, "-s3-endpoint=" + s3Endpoint(), "-s3-path-style",
		"-signing-key-dir=" + keyDir, "-key-ids=" + strings.Join(oldIDs, ","), "-before=" + time.Now().Add(time.Minute).UTC().Format(time.RFC3339),
		"-trusted-key-ids=" + strings.Join(slices.Concat(trustedIDs(t), oldIDs), ","),
	}
	var report strings.Builder
	if err := run(t.Context(), revoke, &report, io.Discard); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"endorse " + repoID + ": 1 messages", "endorse audit: 1 messages"} {
		if !strings.Contains(report.String(), want) {
			t.Errorf("report without -write lacks %q:\n%s", want, report.String())
		}
	}
	for e, err := range store.List(t.Context(), "auth/endorsements/", "") {
		if err != nil {
			t.Fatal(err)
		}
		t.Fatalf("report without -write wrote %s", e.Key)
	}

	if err := run(t.Context(), slices.Concat(revoke, []string{"-write"}), io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if out, err := git(t, work, push...); err != nil {
		t.Fatalf("git %s after the endorsement: %v\n%s", push[0], err, out)
	}
	select {
	case <-got:
	case <-time.After(2 * eventbridge.SweepEvery):
		t.Fatal("no event within two sweeps of the endorsement")
	}
}
