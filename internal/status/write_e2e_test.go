//go:build e2e

package status_test

import (
	"cmp"
	"crypto/rand"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/faultproxy"
	"github.com/KimNorgaard/margit/internal/objectstore/s3"
	"github.com/KimNorgaard/margit/internal/status"
)

// Both the creation and the update land, but neither reply reaches the SDK.
// Each report must find its own row without sending another PUT.
func TestPublishLostRepliesS3(t *testing.T) {
	bucket := "status-" + strings.ToLower(rand.Text())
	p := faultproxy.New(t, cmp.Or(os.Getenv("MARGIT_TEST_S3_ENDPOINT"), "http://127.0.0.1:7070"), bucket)
	cfg := aws.Config{
		Region: "us-east-1",
		Credentials: credentials.NewStaticCredentialsProvider(
			cmp.Or(os.Getenv("MARGIT_TEST_S3_ACCESS_KEY"), "margit"),
			cmp.Or(os.Getenv("MARGIT_TEST_S3_SECRET_KEY"), "margit-secret"), ""),
	}
	opts := func(o *awss3.Options) {
		o.BaseEndpoint = aws.String(p.URL())
		o.UsePathStyle = true
	}
	if _, err := awss3.NewFromConfig(cfg, opts).CreateBucket(t.Context(), &awss3.CreateBucketInput{Bucket: &bucket}); err != nil {
		t.Fatal(err)
	}
	s := s3.New(cfg, bucket, opts)
	p.Add(faultproxy.Rule{Op: faultproxy.OpPut, Key: statusKey, Fault: faultproxy.DropResponse()})

	match, none := "", "*"
	for i := 1; i <= 2; i++ {
		before := len(p.Log())
		if err := status.Publish(t.Context(), s, report(i)); err != nil {
			t.Fatal(err)
		}
		log := p.Log()[before:]
		got := snapshot(t, s)
		if n := len(got.Statuses.GetRows()); n != i {
			t.Fatalf("got %d rows, want %d", n, i)
		}
		for j, stored := range got.Statuses.GetRows() {
			if !proto.Equal(stored, report(i-j).Row) {
				t.Fatalf("report %d: wrong row at index %d", i, j)
			}
		}

		puts, readBack := 0, false
		for _, req := range log {
			if req.Op == faultproxy.OpPut {
				puts++
				if req.Key != statusKey || req.IfMatch != match || req.IfNoneMatch != none || req.StoreStatus/100 != 2 || req.ClientStatus != 0 {
					t.Fatalf("unexpected conditional PUT: %+v", req)
				}
			}
			if req.Op == faultproxy.OpGet && req.Key == statusKey && req.ETag == string(got.Version) && req.ClientStatus == http.StatusOK {
				readBack = true
			}
		}
		if puts != 1 || !readBack {
			t.Fatalf("report %d: %d PUTs, read back stored version: %t", i, puts, readBack)
		}
		match, none = string(got.Version), ""
	}
}
