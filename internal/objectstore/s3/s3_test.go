//go:build e2e

package s3_test

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"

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

func config() (aws.Config, func(*awss3.Options)) {
	cfg := aws.Config{
		Region: "us-east-1",
		Credentials: credentials.NewStaticCredentialsProvider(
			env("MARGIT_TEST_S3_ACCESS_KEY", "margit"),
			env("MARGIT_TEST_S3_SECRET_KEY", "margit-secret"), ""),
	}
	endpoint := env("MARGIT_TEST_S3_ENDPOINT", "http://127.0.0.1:7070")
	opts := func(o *awss3.Options) {
		o.BaseEndpoint = &endpoint
		o.UsePathStyle = true
	}
	return cfg, opts
}

func TestContract(t *testing.T) {
	cfg, opts := config()
	admin := awss3.NewFromConfig(cfg, opts)
	objectstoretest.Run(t, func(t *testing.T) objectstoretest.Store {
		t.Helper()
		b := make([]byte, 8)
		_, _ = rand.Read(b)
		bucket := "contract-" + hex.EncodeToString(b)
		if _, err := admin.CreateBucket(t.Context(), &awss3.CreateBucketInput{Bucket: &bucket}); err != nil {
			t.Fatalf("create bucket: %v", err)
		}
		return s3.New(cfg, bucket, opts)
	})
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
