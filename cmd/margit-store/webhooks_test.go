package main

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/eventbridge"
	"github.com/KimNorgaard/margit/internal/metrics"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
)

// webhookArgs returns serve arguments with -webhooks set to a file holding
// config, with store requests going to endpoint.
func webhookArgs(t *testing.T, endpoint, config string) []string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "secret"), []byte("webhook secret only for testing!\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "webhooks.json")
	if err := os.WriteFile(p, []byte(strings.ReplaceAll(config, "SECRET", filepath.Join(dir, "secret"))), 0o600); err != nil {
		t.Fatal(err)
	}
	return []string{
		"serve", "-admin-listen=127.0.0.1:0", "-store=s3", "-bucket=b", "-signing-key-dir=" + keyDir, "-token-key-dir=" + tokenKeyDir, "-cache-dir=" + t.TempDir(),
		"-trusted-key-ids=" + strings.Join(trustedIDs(t), ","), "-s3-endpoint=" + endpoint, "-s3-path-style",
		"-public-url=https://git.example.com", "-webhooks=" + p,
	}
}

const goodWebhooks = `{"webhooks": [{"name": "tekton", "url": "http://el.ci.svc:8080", "repos": ["acme/*"], "secret_file": "SECRET"}]}`

func TestWebhooksUsage(t *testing.T) {
	isolate(t)
	srv, n := countingServer(t, http.StatusOK)
	base := webhookArgs(t, srv.URL, goodWebhooks)
	for name, args := range map[string][]string{
		"no public URL":   set(base, "public-url", ""),
		"http public URL": set(base, "public-url", "http://git.example.com"),
	} {
		if err := run(t.Context(), args, io.Discard, io.Discard); !errors.Is(err, errUsage) {
			t.Errorf("%s: %v, want errUsage", name, err)
		}
	}
	if n.Load() != 0 {
		t.Fatalf("%d store requests after a usage error", n.Load())
	}
}

// -public-url without OIDC is accepted when -webhooks is set, so serve gets
// as far as the store.
func TestWebhooksWithoutOIDC(t *testing.T) {
	isolate(t)
	srv, n := countingServer(t, http.StatusInternalServerError)
	err := run(t.Context(), webhookArgs(t, srv.URL, goodWebhooks), io.Discard, io.Discard)
	if err == nil || errors.Is(err, errUsage) || !strings.Contains(err.Error(), "probe") {
		t.Fatalf("run = %v, want a probe error", err)
	}
	if n.Load() == 0 {
		t.Fatal("no request reached -s3-endpoint")
	}
}

// A bad webhook file fails before the store sees a request.
func TestWebhooksBadFile(t *testing.T) {
	isolate(t)
	srv, n := countingServer(t, http.StatusOK)
	args := webhookArgs(t, srv.URL, `{"webhooks": [{"name": "tekton"}]}`)
	err := run(t.Context(), args, io.Discard, io.Discard)
	if !errors.Is(err, eventbridge.ErrConfig) {
		t.Fatalf("run = %v, want eventbridge.ErrConfig", err)
	}
	if n.Load() != 0 {
		t.Fatalf("%d store requests before the webhook file check failed", n.Load())
	}
}

// stop ends the bridge even while ctx lives, so serve returns when the HTTP
// server fails on its own.
func TestStartBridgeStop(t *testing.T) {
	c := config{webhooks: []eventbridge.Webhook{{Name: "tekton"}}}
	_, stop := startBridge(t.Context(), fake.New(nil), c, metrics.NewRegistry(), slog.New(slog.DiscardHandler))
	done := make(chan struct{})
	go func() {
		stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("stop didn't return while ctx lives")
	}
}
