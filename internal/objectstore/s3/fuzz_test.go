package s3_test

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/s3"
)

// replies answers the first request with status, etag and body and the rest
// with an empty page, so a continuation token in body can't make a list
// endless.
type replies struct {
	status     int
	etag, body string
	sent       bool
}

func (r *replies) Do(req *http.Request) (*http.Response, error) {
	status, body := r.status, r.body
	if r.sent {
		status, body = http.StatusOK, "<ListBucketResult/>"
	}
	r.sent = true
	return &http.Response{
		StatusCode: status, Header: http.Header{"Etag": {r.etag}}, ContentLength: int64(len(body)),
		Body: io.NopCloser(bytes.NewReader([]byte(body))), Request: req,
	}, nil
}

// FuzzReplies feeds one reply to Get, Put and List. Put must return the ETag
// unchanged or one of the errors from which the WAL decides whether a push
// landed.
func FuzzReplies(f *testing.F) {
	const list = `<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>t</NextContinuationToken>` +
		`<Contents><Key>k/a</Key><Size>3</Size><ETag>"v"</ETag><LastModified>2026-01-02T03:04:05Z</LastModified></Contents>` +
		`<CommonPrefixes><Prefix>k/b/</Prefix></CommonPrefixes></ListBucketResult>`
	f.Add(uint8(0), `"v"`, list)
	f.Add(uint8(0), `W/"v"`, `<ListBucketResult><Contents><Size>x</Size></Contents></ListBucketResult>`)
	f.Add(uint8(0), `"v"`, `<`)
	f.Add(uint8(0), `"v"`, `<PutObjectOutput><ETag>"body"</ETag></PutObjectOutput>`)
	f.Add(uint8(0), "", `<PutObjectOutput><ETag>"body"</ETag></PutObjectOutput>`)
	f.Add(uint8(1), "", `<Error><Code>PreconditionFailed</Code></Error>`)
	f.Add(uint8(2), "", `<Error><Code>ConditionalRequestConflict</Code></Error>`)
	f.Add(uint8(3), "", `<Error><Code>NoSuchKey</Code><Message>m</Message></Error>`)
	f.Add(uint8(3), "", `<Error><Code>NoSuchBucket</Code></Error>`)
	f.Add(uint8(4), "", `denied`)
	f.Add(uint8(5), "", "")
	f.Fuzz(func(t *testing.T, code uint8, etag, body string) {
		// HTTP drops white space around a header's value.
		etag = strings.TrimSpace(etag)
		status := []int{http.StatusOK, http.StatusPreconditionFailed, http.StatusConflict, http.StatusNotFound, http.StatusForbidden, http.StatusNotModified}[code%6]
		store := func() *s3.Store {
			cfg := aws.Config{
				Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("key", "secret", ""),
				HTTPClient: &replies{status: status, etag: etag, body: body},
			}
			return s3.New(cfg, "bucket", func(o *awss3.Options) {
				o.BaseEndpoint = aws.String("http://s3.invalid")
				o.UsePathStyle = true
				o.Retryer = aws.NopRetryer{}
			})
		}

		if o, err := store().Get(t.Context(), "k", ""); err == nil {
			_ = o.Body.Close()
			if status != http.StatusOK || string(o.Version) != etag {
				t.Fatalf("Get returned version %q for status %d and ETag %q", o.Version, status, etag)
			}
		}

		v, err := store().Put(t.Context(), "k", strings.NewReader("x"), 1, objectstore.CreateOnly())
		switch {
		case err == nil:
			if status != http.StatusOK || string(v) != etag {
				t.Fatalf("Put returned version %q for status %d and ETag %q", v, status, etag)
			}
		case errors.Is(err, objectstore.ErrPreconditionFailed) == errors.Is(err, objectstore.ErrUnknownOutcome),
			errors.Is(err, objectstore.ErrPreconditionFailed) != (status == http.StatusPreconditionFailed || status == http.StatusConflict):
			t.Fatalf("Put with status %d: %v", status, err)
		}

		for _, err := range store().List(t.Context(), "k/", "/") {
			if err != nil {
				break
			}
			if status != http.StatusOK {
				t.Fatalf("List returned an entry for status %d", status)
			}
		}
	})
}
