//go:build e2e

package wal_test

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/faultproxy"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/s3"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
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
	bucket := "wal-" + hex.EncodeToString(b)
	if _, err := awss3.NewFromConfig(cfg, opts).CreateBucket(t.Context(), &awss3.CreateBucketInput{Bucket: &bucket}); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	p := faultproxy.New(t, endpoint, bucket)
	cfg, opts = s3Config(p.URL())
	return p, s3.New(cfg, bucket, opts)
}

// TestLinearizableS3 runs the writers through the fault proxy against a real
// store, so lost replies come from closed connections and 412s and 5xx from
// HTTP.
func TestLinearizableS3(t *testing.T) {
	p, s := newBucket(t)

	b, err := proto.Marshal(&margitv1.Manifest{
		SchemaVersion: manifest.SchemaVersion,
		WriterToken:   []byte("initial"),
		DefaultBranch: []byte("refs/heads/main"),
		Seq:           1,
		Refs:          []*margitv1.Ref{{Name: []byte("refs/heads/main"), Oid: oidA}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(t.Context(), manifest.Key(repo), bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}

	for range 5 {
		for _, f := range []faultproxy.Fault{
			faultproxy.DropResponse(),
			faultproxy.FailAfter(http.StatusPreconditionFailed, "PreconditionFailed"),
			faultproxy.FailAfter(http.StatusServiceUnavailable, "SlowDown"),
			faultproxy.Fail(http.StatusServiceUnavailable, "SlowDown"),
			faultproxy.DelayReply(time.Hour),
			faultproxy.Delay(time.Hour),
		} {
			p.Add(faultproxy.Rule{Op: faultproxy.OpPut, Key: "repos/*/manifest", Cond: faultproxy.CondIfMatch, Skip: 2, Times: 1, Fault: f})
		}
	}

	counts := runWriters(t, s, 8, 10, false, nil)
	if counts[resOK] == 0 || counts[resConflict] == 0 || counts[resUnknown] == 0 {
		t.Fatalf("results %v, want commits, conflicts and unknown outcomes", counts)
	}
}

// TestLinearizableCompactS3 is TestLinearizableS3 with a compactor folding
// entries and GC deleting while the writers push.
func TestLinearizableCompactS3(t *testing.T) {
	p, s := newBucket(t)

	b, err := proto.Marshal(&margitv1.Manifest{
		SchemaVersion: manifest.SchemaVersion,
		WriterToken:   []byte("initial"),
		DefaultBranch: []byte("refs/heads/main"),
		Seq:           1,
		Refs:          []*margitv1.Ref{{Name: []byte("refs/heads/main"), Oid: oidA}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(t.Context(), manifest.Key(repo), bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}

	for range 5 {
		for _, f := range []faultproxy.Fault{
			faultproxy.DropResponse(),
			faultproxy.FailAfter(http.StatusPreconditionFailed, "PreconditionFailed"),
			faultproxy.FailAfter(http.StatusServiceUnavailable, "SlowDown"),
			faultproxy.Fail(http.StatusServiceUnavailable, "SlowDown"),
			faultproxy.DelayReply(time.Hour),
			faultproxy.Delay(time.Hour),
		} {
			p.Add(faultproxy.Rule{Op: faultproxy.OpPut, Key: "repos/*/manifest", Cond: faultproxy.CondIfMatch, Skip: 2, Times: 1, Fault: f})
		}
	}

	counts := runWriters(t, s, 8, 40, true, nil)
	if counts[resOK] == 0 || counts[resConflict] == 0 || counts[resUnknown] == 0 || counts["compact "+resOK] == 0 || counts["gc deleted"] == 0 {
		t.Fatalf("results %v, want commits, conflicts, unknown outcomes, compactions and deletes", counts)
	}
	if snap, err := manifest.Read(t.Context(), s, repo); err != nil || snap.Manifest.GetCheckpoint() == nil {
		t.Fatalf("manifest = %v, %v, want a checkpoint", snap.Manifest, err)
	}
}
