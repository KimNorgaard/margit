//go:build e2e

package s3_test

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/KimNorgaard/margit/internal/faultproxy"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/objectstoretest"
	"github.com/KimNorgaard/margit/internal/objectstore/s3"
)

// env returns the variable, or def when it isn't set. The defaults match
// compose.yaml.
func env(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func endpoint() *string {
	e := env("MARGIT_TEST_S3_ENDPOINT", "http://127.0.0.1:7070")
	return &e
}

func config() (aws.Config, func(*awss3.Options)) {
	cfg := aws.Config{
		Region: "us-east-1",
		Credentials: credentials.NewStaticCredentialsProvider(
			env("MARGIT_TEST_S3_ACCESS_KEY", "margit"),
			env("MARGIT_TEST_S3_SECRET_KEY", "margit-secret"), ""),
	}
	opts := func(o *awss3.Options) {
		o.BaseEndpoint = endpoint()
		o.UsePathStyle = true
	}
	return cfg, opts
}

// newBucket creates an empty bucket and returns its name.
func newBucket(t *testing.T) string {
	t.Helper()
	return createBucket(t, &awss3.CreateBucketInput{})
}

func createBucket(t *testing.T, in *awss3.CreateBucketInput) string {
	t.Helper()
	cfg, opts := config()
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	bucket := "contract-" + hex.EncodeToString(b)
	in.Bucket = &bucket
	if _, err := awss3.NewFromConfig(cfg, opts).CreateBucket(t.Context(), in); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	return bucket
}

// viaProxy returns a store for bucket that talks to the server through p.
func viaProxy(p *faultproxy.Proxy, bucket string) *s3.Store {
	cfg, opts := config()
	url := p.URL()
	return s3.New(cfg, bucket, opts, func(o *awss3.Options) { o.BaseEndpoint = &url })
}

func TestContract(t *testing.T) {
	cfg, opts := config()
	objectstoretest.Run(t, func(t *testing.T) objectstoretest.Store {
		t.Helper()
		return s3.New(cfg, newBucket(t), opts)
	})
}

// TestContractVersioned runs the contract on a bucket with versioning, which
// docs/recovery.md asks for. A delete there leaves a delete marker.
func TestContractVersioned(t *testing.T) {
	cfg, opts := config()
	objectstoretest.Run(t, func(t *testing.T) objectstoretest.Store {
		t.Helper()
		return s3.New(cfg, newVersionedBucket(t), opts)
	})
}

func newVersionedBucket(t *testing.T) string {
	t.Helper()
	cfg, opts := config()
	bucket := newBucket(t)
	if _, err := awss3.NewFromConfig(cfg, opts).PutBucketVersioning(t.Context(), &awss3.PutBucketVersioningInput{
		Bucket:                  &bucket,
		VersioningConfiguration: &types.VersioningConfiguration{Status: types.BucketVersioningStatusEnabled},
	}); err != nil {
		t.Fatalf("turn on versioning: %v", err)
	}
	return bucket
}

// TestObjectLock checks that margit can replace and delete objects in a bucket
// whose object lock keeps every version for a day.
func TestObjectLock(t *testing.T) {
	cfg, opts := config()
	bucket := createBucket(t, &awss3.CreateBucketInput{ObjectLockEnabledForBucket: aws.Bool(true)})
	if _, err := awss3.NewFromConfig(cfg, opts).PutObjectLockConfiguration(t.Context(), &awss3.PutObjectLockConfigurationInput{
		Bucket: &bucket,
		ObjectLockConfiguration: &types.ObjectLockConfiguration{
			ObjectLockEnabled: types.ObjectLockEnabledEnabled,
			Rule: &types.ObjectLockRule{DefaultRetention: &types.DefaultRetention{
				Mode: types.ObjectLockRetentionModeGovernance, Days: aws.Int32(1),
			}},
		},
	}); err != nil {
		t.Fatalf("turn on object lock: %v", err)
	}
	st := s3.New(cfg, bucket, opts)
	if _, err := st.Put(t.Context(), "k", strings.NewReader("x"), 1, objectstore.CreateOnly()); err != nil {
		if strings.Contains(err.Error(), "Content-MD5 OR x-amz-checksum-") {
			t.Skip("the store requires a checksum, see https://github.com/KimNorgaard/margit/issues/544")
		}
		t.Fatal(err)
	}
	if err := objectstore.Probe(t.Context(), st); err != nil {
		t.Error(err)
	}
	if err := st.Delete(t.Context(), "k"); err != nil {
		t.Errorf("Delete: %v", err)
	}
	if _, err := st.Get(t.Context(), "k", ""); !errors.Is(err, objectstore.ErrNotFound) {
		t.Errorf("Get after Delete: got %v, want ErrNotFound", err)
	}
}

// TestContractThroughProxy checks that the proxy is transparent, including to
// SigV4 signatures.
func TestContractThroughProxy(t *testing.T) {
	objectstoretest.Run(t, func(t *testing.T) objectstoretest.Store {
		t.Helper()
		bucket := newBucket(t)
		return viaProxy(faultproxy.New(t, *endpoint(), bucket), bucket)
	})
}

// TestLostReply is the case from docs/prior-art.md: the store applies a
// conditional write but the client never learns the outcome.
func TestLostReply(t *testing.T) {
	bucket := newBucket(t)
	p := faultproxy.New(t, *endpoint(), bucket)
	st := viaProxy(p, bucket)
	p.Add(faultproxy.Rule{Op: faultproxy.OpPut, Cond: faultproxy.CondCreateOnly, Times: 1, Fault: faultproxy.DropResponse()})
	p.Add(faultproxy.Rule{
		Op: faultproxy.OpPut, Cond: faultproxy.CondIfMatch, Times: 1,
		Fault: faultproxy.FailAfter(http.StatusPreconditionFailed, "PreconditionFailed"),
	})

	if _, err := st.Put(t.Context(), "k", strings.NewReader("v1"), 2, objectstore.CreateOnly()); !errors.Is(err, objectstore.ErrUnknownOutcome) {
		t.Fatalf("Put with a dropped reply: got %v, want ErrUnknownOutcome", err)
	}
	o, err := st.Get(t.Context(), "k", "")
	if err != nil {
		t.Fatalf("Get after a dropped reply: %v", err)
	}
	_ = o.Body.Close()
	if _, err := st.Put(t.Context(), "k", strings.NewReader("v2"), 2, objectstore.IfMatch(o.Version)); !errors.Is(err, objectstore.ErrPreconditionFailed) {
		t.Fatalf("Put with a replaced reply: got %v, want ErrPreconditionFailed", err)
	}
	o, err = st.Get(t.Context(), "k", "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = o.Body.Close() }()
	if b, _ := io.ReadAll(o.Body); string(b) != "v2" {
		t.Errorf("body = %q, want v2, because the store applied the write", b)
	}
	if n := len(p.Log()); n != 4 {
		t.Errorf("proxy saw %d requests, want 4, because SDK retries are off", n)
	}
}

// TestMissingBucket checks that a missing bucket, which S3 also answers with
// 404, isn't mistaken for a missing key.
func TestMissingBucket(t *testing.T) {
	cfg, opts := config()
	st := s3.New(cfg, "no-such-bucket-margit", opts)
	body := strings.NewReader("x")
	if _, err := st.Get(t.Context(), "k", ""); err == nil || errors.Is(err, objectstore.ErrNotFound) {
		t.Errorf("Get: got %v, want an error other than ErrNotFound", err)
	}
	if _, err := st.Put(t.Context(), "k", body, 1, objectstore.CreateOnly()); !errors.Is(err, objectstore.ErrUnknownOutcome) {
		t.Errorf("Put CreateOnly: got %v, want ErrUnknownOutcome", err)
	}
	if _, err := body.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Put(t.Context(), "k", body, 1, objectstore.IfMatch("v")); !errors.Is(err, objectstore.ErrUnknownOutcome) {
		t.Errorf("Put IfMatch: got %v, want ErrUnknownOutcome", err)
	}
	if err := st.Delete(t.Context(), "k"); err == nil {
		t.Error("Delete: got nil, want an error")
	}
}

func TestProbe(t *testing.T) {
	cfg, opts := config()
	if err := objectstore.Probe(t.Context(), s3.New(cfg, newBucket(t), opts)); err != nil {
		t.Fatalf("Probe: %v", err)
	}
}

// TestProbeVersioned fails on Ceph RGW, which lets concurrent writers win on a
// versioned bucket. See docs/adr/0062-probe-concurrent-writers.md.
func TestProbeVersioned(t *testing.T) {
	cfg, opts := config()
	if err := objectstore.Probe(t.Context(), s3.New(cfg, newVersionedBucket(t), opts)); err != nil {
		t.Fatalf("Probe: %v", err)
	}
}

// TestProbeThroughProxy checks the requests the probe sends.
func TestProbeThroughProxy(t *testing.T) {
	bucket := newBucket(t)
	p := faultproxy.New(t, *endpoint(), bucket)
	if err := objectstore.Probe(t.Context(), viaProxy(p, bucket)); err != nil {
		t.Fatalf("Probe: %v", err)
	}
	for _, r := range p.Log() {
		if r.Op == faultproxy.OpDelete {
			t.Errorf("Probe sent a delete for %s", r.Key)
		}
	}
	if n := len(p.Log()); n != 23 {
		t.Errorf("proxy saw %d requests, want 23", n)
	}
}

// TestProbeFaults fails the steps that expect success. Faults on Get fire on
// every attempt, because SDK retries are on for Get.
func TestProbeFaults(t *testing.T) {
	cases := []struct {
		step int
		rule faultproxy.Rule
	}{
		{2, faultproxy.Rule{Op: faultproxy.OpPut, Cond: faultproxy.CondCreateOnly, Fault: faultproxy.DropResponse()}},
		{4, faultproxy.Rule{Op: faultproxy.OpPut, Cond: faultproxy.CondIfMatch, Fault: faultproxy.FailAfter(http.StatusInternalServerError, "InternalError")}},
		{6, faultproxy.Rule{Op: faultproxy.OpGet, Fault: faultproxy.FailAfter(http.StatusServiceUnavailable, "SlowDown")}},
		{8, faultproxy.Rule{Op: faultproxy.OpGet, Skip: 2, Fault: faultproxy.DropResponse()}},
	}
	for _, c := range cases {
		t.Run(fmt.Sprint("step ", c.step), func(t *testing.T) {
			bucket := newBucket(t)
			p := faultproxy.New(t, *endpoint(), bucket)
			p.Add(c.rule)
			err := objectstore.Probe(t.Context(), viaProxy(p, bucket))
			if err == nil || !strings.Contains(err.Error(), fmt.Sprintf(": step %d: ", c.step)) {
				t.Errorf("Probe: got %v, want a failure at step %d", err, c.step)
			}
		})
	}
}
