package s3_test

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/s3"
)

// recorder is an S3 endpoint that answers every request with 200 and etag,
// and records the request headers.
type recorder struct {
	mu   sync.Mutex
	etag string
	reqs []http.Header
}

func (r *recorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	_, _ = io.Copy(io.Discard, req.Body)
	r.mu.Lock()
	r.reqs = append(r.reqs, req.Header.Clone())
	etag := r.etag
	r.mu.Unlock()
	w.Header().Set("ETag", etag)
	_, _ = io.WriteString(w, "body")
}

// last returns the headers of the last request.
func (r *recorder) last(t *testing.T) http.Header {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.reqs) == 0 {
		t.Fatal("no request recorded")
	}
	return r.reqs[len(r.reqs)-1]
}

func recordingStore(t *testing.T) (*s3.Store, *recorder) {
	t.Helper()
	rec := &recorder{etag: `"v"`}
	srv := httptest.NewServer(rec)
	t.Cleanup(srv.Close)
	cfg := aws.Config{
		Region:      "us-east-1",
		Credentials: credentials.NewStaticCredentialsProvider("key", "secret", ""),
	}
	return s3.New(cfg, "bucket", func(o *awss3.Options) {
		o.BaseEndpoint = aws.String(srv.URL)
		o.UsePathStyle = true
	}), rec
}

// Without its version, the caller can't replace the object it wrote. An
// unknown outcome makes it read the object back.
func TestPutWithoutETag(t *testing.T) {
	s, rec := recordingStore(t)
	rec.etag = ""
	v, err := s.Put(t.Context(), "k", strings.NewReader("x"), 1, objectstore.CreateOnly())
	if v != "" || !errors.Is(err, objectstore.ErrUnknownOutcome) {
		t.Fatalf("Put = %q, %v, want ErrUnknownOutcome", v, err)
	}
}

// Versions are opaque, so they go back to the store byte for byte, quotes and
// all.
func TestVersionVerbatim(t *testing.T) {
	versions := []objectstore.Version{`"0123abcd"`, `"5d41402abc4b2a76b9719d911017c592-3"`, `W/"weak"`, "unquoted"}
	for _, v := range versions {
		s, rec := recordingStore(t)
		rec.mu.Lock()
		rec.etag = string(v)
		rec.mu.Unlock()

		o, err := s.Get(t.Context(), "k", v)
		if err != nil {
			t.Fatalf("Get(%s): %v", v, err)
		}
		_ = o.Body.Close()
		if got := rec.last(t).Get("If-None-Match"); got != string(v) {
			t.Errorf("Get sent If-None-Match %s, want %s", got, v)
		}
		if o.Version != v {
			t.Errorf("Get returned version %s, want %s", o.Version, v)
		}

		got, err := s.Put(t.Context(), "k", strings.NewReader("x"), 1, objectstore.IfMatch(v))
		if err != nil {
			t.Fatalf("Put(IfMatch(%s)): %v", v, err)
		}
		if got != v {
			t.Errorf("Put returned version %s, want %s", got, v)
		}
		if got := rec.last(t).Get("If-Match"); got != string(v) {
			t.Errorf("Put sent If-Match %s, want %s", got, v)
		}
	}
}

// Neither GetObject nor PutObject requires a checksum, so the client sends
// none and asks for none.
func TestNoChecksums(t *testing.T) {
	s, rec := recordingStore(t)
	if _, err := s.Put(t.Context(), "k", strings.NewReader("body"), 4, objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}
	o, err := s.Get(t.Context(), "k", "")
	if err != nil {
		t.Fatal(err)
	}
	_ = o.Body.Close()

	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.reqs) != 2 {
		t.Fatalf("recorded %d requests, want 2", len(rec.reqs))
	}
	for i, h := range rec.reqs {
		for name, vals := range h {
			lower := strings.ToLower(name)
			if strings.HasPrefix(lower, "x-amz-checksum") || lower == "x-amz-sdk-checksum-algorithm" || lower == "x-amz-trailer" {
				t.Errorf("request %d sent %s: %q", i, name, vals)
			}
		}
		if ce := h.Get("Content-Encoding"); strings.Contains(ce, "aws-chunked") {
			t.Errorf("request %d sent Content-Encoding %q", i, ce)
		}
	}
}

// The SDK signs a body's hash only over plain HTTP. Over HTTPS the signature
// covers the headers alone, and TLS protects the body.
func TestPayloadSigning(t *testing.T) {
	sum := sha256.Sum256([]byte("body"))
	for name, tc := range map[string]struct {
		start func(http.Handler) *httptest.Server
		want  string
	}{
		"http":  {httptest.NewServer, hex.EncodeToString(sum[:])},
		"https": {httptest.NewTLSServer, "UNSIGNED-PAYLOAD"},
	} {
		t.Run(name, func(t *testing.T) {
			rec := &recorder{etag: `"v"`}
			srv := tc.start(rec)
			defer srv.Close()
			s := s3.New(aws.Config{
				Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("key", "secret", ""), HTTPClient: srv.Client(),
			}, "bucket", func(o *awss3.Options) {
				o.BaseEndpoint = aws.String(srv.URL)
				o.UsePathStyle = true
			})
			if _, err := s.Put(t.Context(), "k", strings.NewReader("body"), 4, objectstore.CreateOnly()); err != nil {
				t.Fatal(err)
			}
			h := rec.last(t)
			if got := h.Get("X-Amz-Content-Sha256"); got != tc.want {
				t.Errorf("X-Amz-Content-Sha256 = %q, want %q", got, tc.want)
			}
			if auth := h.Get("Authorization"); !strings.Contains(auth, "x-amz-content-sha256") {
				t.Errorf("the signature doesn't cover X-Amz-Content-Sha256: %q", auth)
			}
		})
	}
}
