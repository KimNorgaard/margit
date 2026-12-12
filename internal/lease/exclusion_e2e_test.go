//go:build e2e

package lease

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

	"github.com/KimNorgaard/margit/internal/faultproxy"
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

// TestExclusionS3 runs the processes through the fault proxy against a real
// store, so lost replies come from closed connections and 412s and 5xx from
// HTTP.
func TestExclusionS3(t *testing.T) {
	endpoint := env("MARGIT_TEST_S3_ENDPOINT", "http://127.0.0.1:7070")
	cfg, opts := s3Config(endpoint)
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	bucket := "lease-" + hex.EncodeToString(b)
	if _, err := awss3.NewFromConfig(cfg, opts).CreateBucket(t.Context(), &awss3.CreateBucketInput{Bucket: &bucket}); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	p := faultproxy.New(t, endpoint, bucket)
	faults := []faultproxy.Fault{
		faultproxy.DropResponse(),
		faultproxy.DelayReply(300 * time.Millisecond),
		faultproxy.Delay(200 * time.Millisecond),
		faultproxy.FailAfter(http.StatusPreconditionFailed, "PreconditionFailed"),
		faultproxy.FailAfter(http.StatusServiceUnavailable, "SlowDown"),
		faultproxy.Fail(http.StatusServiceUnavailable, "SlowDown"),
	}
	for i := range 200 {
		p.Add(faultproxy.Rule{Op: faultproxy.OpPut, Key: key, Skip: 2, Times: 1, Fault: faults[i%len(faults)]})
	}
	cfg, opts = s3Config(p.URL())
	checkExclusion(t, s3.New(cfg, bucket, opts), 5, 10*time.Second, timing{
		ttl: time.Second, validity: 650 * time.Millisecond,
		renew: 120 * time.Millisecond, pause: 1200 * time.Millisecond,
	})
}
