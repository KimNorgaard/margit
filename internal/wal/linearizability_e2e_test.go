//go:build e2e

package wal_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"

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
	return newProxy(t, createBucket(t))
}

func newProxy(t *testing.T, bucket string) (*faultproxy.Proxy, *s3.Store) {
	t.Helper()
	p := faultproxy.New(t, env("MARGIT_TEST_S3_ENDPOINT", "http://127.0.0.1:7070"), bucket)
	cfg, opts := s3Config(p.URL())
	return p, s3.New(cfg, bucket, opts)
}

func createBucket(t *testing.T) string {
	t.Helper()
	endpoint := env("MARGIT_TEST_S3_ENDPOINT", "http://127.0.0.1:7070")
	cfg, opts := s3Config(endpoint)
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	bucket := "wal-" + hex.EncodeToString(b)
	if _, err := awss3.NewFromConfig(cfg, opts).CreateBucket(t.Context(), &awss3.CreateBucketInput{Bucket: &bucket}); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	return bucket
}

// partitioned is a writer's store behind its own proxy. A request that gets no
// usable answer within pushTimeout fails with errPartitioned, apart from a
// manifest CAS, whose outcome the writer has to find out.
type partitioned struct{ *s3.Store }

func (p partitioned) Get(ctx context.Context, key string, ifNoneMatch objectstore.Version) (*objectstore.Object, error) {
	ctx, cancel := context.WithTimeout(ctx, pushTimeout)
	defer cancel()
	o, err := p.Store.Get(ctx, key, ifNoneMatch)
	if errors.Is(err, objectstore.ErrNotFound) || errors.Is(err, objectstore.ErrNotModified) {
		return nil, err
	}
	if err != nil {
		return nil, errors.Join(errPartitioned, err)
	}
	defer func() { _ = o.Body.Close() }()
	b, err := io.ReadAll(o.Body)
	if err != nil {
		return nil, errors.Join(errPartitioned, err)
	}
	o.Body = io.NopCloser(bytes.NewReader(b))
	return o, nil
}

func (p partitioned) Put(ctx context.Context, key string, body io.ReadSeeker, size int64, cond objectstore.Condition) (objectstore.Version, error) {
	v, err := p.Store.Put(ctx, key, body, size, cond)
	if errors.Is(err, objectstore.ErrUnknownOutcome) && key != manifest.Key(repo) {
		return v, errors.Join(errPartitioned, err)
	}
	return v, err
}

// TestLinearizablePartitionS3 cuts each writer off from the store in turn,
// with every request affected, while the others keep pushing.
func TestLinearizablePartitionS3(t *testing.T) {
	bucket := createBucket(t)
	_, s := newProxy(t, bucket)
	initManifest(t, s)
	counts := runWriters(t, s, 6, 25, false, func(c int, _ writerStore) writerStore {
		p, ps := newProxy(t, bucket)
		for i, f := range []faultproxy.Fault{
			// The store applies the requests, and the replies are lost.
			faultproxy.DropResponse(),
			// No request arrives.
			faultproxy.Delay(time.Hour),
			faultproxy.Fail(http.StatusServiceUnavailable, "SlowDown"),
			faultproxy.Delay(30 * time.Millisecond),
		} {
			// The offsets put the start of a partition at a different step of
			// a push for each writer.
			p.Add(faultproxy.Rule{Skip: 10 + c + i, Times: 6, Fault: f})
		}
		return partitioned{ps}
	})
	if counts[resOK] == 0 || counts[resConflict] == 0 || counts[resFailed] == 0 {
		t.Fatalf("results %v, want commits, conflicts and failed pushes", counts)
	}
}

func initManifest(t *testing.T, s *s3.Store) {
	t.Helper()
	b, err := manifest.Encode(&margitv1.Manifest{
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
}

// TestLinearizableS3 runs the writers through the fault proxy against a real
// store, so lost replies come from closed connections and 412s and 5xx from
// HTTP.
func TestLinearizableS3(t *testing.T) {
	p, s := newBucket(t)

	initManifest(t, s)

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

	initManifest(t, s)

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
	if counts[resOK] == 0 || counts[resConflict] == 0 || counts[resUnknown] == 0 || counts["compact "+resOK] == 0 || counts["gc deleted"] == 0 || counts["gc deleted replaced nodes"] == 0 || counts["gc retired"] == 0 {
		t.Fatalf("results %v, want commits, conflicts, unknown outcomes, compactions, deletes, and deleted observations and replaced review nodes", counts)
	}
	if snap, err := manifest.Read(t.Context(), s, repo); err != nil || snap.Manifest.GetCheckpoint() == nil {
		t.Fatalf("manifest = %v, %v, want a checkpoint", snap.Manifest, err)
	}
}
