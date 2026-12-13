//go:build e2e

package createrepo_test

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/KimNorgaard/margit/internal/audit"
	"github.com/KimNorgaard/margit/internal/faultproxy"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/objectstore/s3"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/usecases/createorg"
	"github.com/KimNorgaard/margit/internal/wal"
)

// env returns the variable, or def when it isn't set. The defaults match
// compose.yaml.
func env(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func s3Config(endpoint string) (aws.Config, func(*awss3.Options)) {
	cfg := aws.Config{
		Region: "us-east-1",
		Credentials: credentials.NewStaticCredentialsProvider(
			env("MARGIT_TEST_S3_ACCESS_KEY", "margit"),
			env("MARGIT_TEST_S3_SECRET_KEY", "margit-secret"), ""),
	}
	return cfg, func(o *awss3.Options) {
		o.BaseEndpoint = &endpoint
		o.UsePathStyle = true
	}
}

// newBucket creates an empty bucket on the local server and returns a fault
// proxy in front of it and a store that talks through the proxy.
func newBucket(t *testing.T) (*faultproxy.Proxy, *s3.Store) {
	t.Helper()
	endpoint := env("MARGIT_TEST_S3_ENDPOINT", "http://127.0.0.1:7070")
	cfg, opts := s3Config(endpoint)
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	bucket := "createrepo-" + hex.EncodeToString(b)
	if _, err := awss3.NewFromConfig(cfg, opts).CreateBucket(t.Context(), &awss3.CreateBucketInput{Bucket: &bucket}); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	p := faultproxy.New(t, endpoint, bucket)
	cfg, opts = s3Config(p.URL())
	return p, s3.New(cfg, bucket, opts)
}

// Concurrent creates of one name against a real store, with lost replies, 412s
// and 5xx on the claims, produce at most one success, and the claim names the
// winner.
func TestCreateConcurrentS3(t *testing.T) {
	p, s := newBucket(t)
	if _, err := createorg.Create(t.Context(), s, audit.NewWriter(s, signingtest.Signer(), time.Now), wal.Actor{}, "acme"); err != nil {
		t.Fatal(err)
	}
	for _, f := range []faultproxy.Fault{
		faultproxy.DropResponse(),
		faultproxy.FailAfter(http.StatusPreconditionFailed, "PreconditionFailed"),
		faultproxy.FailAfter(http.StatusServiceUnavailable, "SlowDown"),
		faultproxy.Fail(http.StatusServiceUnavailable, "SlowDown"),
	} {
		p.Add(faultproxy.Rule{Op: faultproxy.OpPut, Key: "names/*/*", Cond: faultproxy.CondCreateOnly, Times: 1, Fault: f})
	}

	ids := concurrentCreates(t, s, 8)
	if len(ids) > 1 {
		t.Fatalf("%d creates succeeded, want at most 1", len(ids))
	}
	if lookup(t, s) == nil {
		if len(ids) == 1 {
			t.Fatalf("create %s succeeded, but the name isn't claimed", ids[0])
		}
		return
	}
	if len(ids) == 1 {
		if c, err := names.Read(t.Context(), s, "acme", "app"); err != nil || c.GetRepoId() != ids[0] {
			t.Fatalf("claim = %v (%v), want winner %s", c, err, ids[0])
		}
	}
}
