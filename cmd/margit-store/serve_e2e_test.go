//go:build e2e

package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/KimNorgaard/margit/internal/objectstore/s3"
	"github.com/KimNorgaard/margit/internal/signing"
)

// s3Endpoint names the host, because the AWS SDK always uses path-style
// addressing for an IP address, and -s3-path-style would then change nothing.
// Without path-style, requests go to <bucket>.localhost, which resolves to
// loopback.
func s3Endpoint() string {
	e := os.Getenv("MARGIT_TEST_S3_ENDPOINT")
	if e == "" {
		e = "http://127.0.0.1:7070"
	}
	return strings.Replace(e, "//127.0.0.1:", "//localhost:", 1)
}

// newBucket creates an empty bucket and returns a store for it.
func newBucket(t *testing.T) (string, *s3.Store) {
	t.Helper()
	cfg, err := awsconfig.LoadDefaultConfig(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	endpoint := s3Endpoint()
	opts := func(o *awss3.Options) {
		o.BaseEndpoint = &endpoint
		o.UsePathStyle = true
	}
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	bucket := "serve-" + hex.EncodeToString(b)
	if _, err := awss3.NewFromConfig(cfg, opts).CreateBucket(t.Context(), &awss3.CreateBucketInput{Bucket: &bucket}); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	return bucket, s3.New(cfg, bucket, opts)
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

func TestServe(t *testing.T) {
	isolate(t)
	bucket, store := newBucket(t)
	ids := trustedIDs(t)
	addr := freeAddr(t)
	args := []string{
		"serve", "-listen=" + addr, "-store=s3", "-bucket=" + bucket, "-signing-key-dir=" + keyDir, "-cache-dir=" + t.TempDir(),
		"-trusted-key-ids=" + strings.Join(ids, ","), "-s3-endpoint=" + s3Endpoint(), "-s3-path-style",
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx, args, io.Discard, io.Discard) }()

	var resp *http.Response
	for deadline := time.Now().Add(30 * time.Second); ; {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+"/", nil)
		var err error
		if resp, err = http.DefaultClient.Do(req); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("run returned %v before serving", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("not serving on %s: %v", addr, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET / = %d, want 404", resp.StatusCode)
	}

	// Smart HTTP refuses every request until authentication exists.
	url := "http://" + addr + "/acme/widgets.git"
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, url+"/info/refs?service=git-upload-pack", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET info/refs = %d, want 401", resp.StatusCode)
	}
	cmd := exec.CommandContext(t.Context(), "git", "ls-remote", url)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("git ls-remote succeeded: %s", out)
	}
	work := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"commit", "-q", "--allow-empty", "-m", "a"}, {"push", url, "HEAD:refs/heads/main"}} {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = work
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0",
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
		out, err := cmd.CombinedOutput()
		if args[0] == "push" {
			if err == nil {
				t.Fatalf("git push succeeded: %s", out)
			}
		} else if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	// The listener opened, so both public keys are in the bucket's key set.
	signer, err := signing.LoadSigner(keyDir)
	if err != nil {
		t.Fatal(err)
	}
	msg := []byte("published")
	sigs, err := signer.Sign(msg)
	if err != nil {
		t.Fatal(err)
	}
	if err := signing.NewVerifier(store, ids).Verify(t.Context(), msg, sigs); err != nil {
		t.Fatalf("verify against the published key set: %v", err)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("run = %v after shutdown", err)
	}
}

func TestServeWithoutPathStyle(t *testing.T) {
	isolate(t)
	bucket, _ := newBucket(t)
	args := []string{
		"serve", "-listen=" + freeAddr(t), "-store=s3", "-bucket=" + bucket, "-signing-key-dir=" + keyDir, "-cache-dir=" + t.TempDir(),
		"-trusted-key-ids=" + strings.Join(trustedIDs(t), ","), "-s3-endpoint=" + s3Endpoint(),
	}

	// If the probe wrongly passes, run serves until the deadline and returns nil.
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	err := run(ctx, args, io.Discard, io.Discard)
	if err == nil || errors.Is(err, errUsage) || !strings.Contains(err.Error(), "probe") {
		t.Fatalf("run = %v, want a probe error", err)
	}
}
