package s3

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/KimNorgaard/margit/internal/objectstore"
)

func TestCheckSize(t *testing.T) {
	cases := []struct {
		body   string
		offset int64
		size   int64
		ok     bool
	}{
		{"abcdef", 0, 6, true},
		{"abcdef", 2, 4, true},
		{"abcdef", 0, 3, false},
		{"abc", 0, 10, false},
		{"", 0, 0, true},
	}
	for _, c := range cases {
		r := strings.NewReader(c.body)
		if _, err := r.Seek(c.offset, 0); err != nil {
			t.Fatal(err)
		}
		err := checkSize(r, c.size)
		if (err == nil) != c.ok {
			t.Errorf("checkSize(%q at %d, %d) = %v, want ok=%v", c.body, c.offset, c.size, err, c.ok)
		}
		if pos, _ := r.Seek(0, 1); pos != c.offset {
			t.Errorf("checkSize moved the body from %d to %d", c.offset, pos)
		}
	}
}

func TestMerge(t *testing.T) {
	objects := []types.Object{{Key: aws.String("a-c")}, {Key: aws.String("a0")}, {Key: aws.String("b")}}
	prefixes := []types.CommonPrefix{{Prefix: aws.String("a/")}, {Prefix: aws.String("c/")}}
	entries := merge(objects, prefixes)
	got := make([]string, 0, len(entries))
	for _, e := range entries {
		k := e.Key
		if e.IsPrefix {
			k += " (prefix)"
		}
		got = append(got, k)
	}
	want := []string{"a-c", "a/ (prefix)", "a0", "b", "c/ (prefix)"}
	if !slices.Equal(got, want) {
		t.Errorf("merge = %q, want %q", got, want)
	}
}

// TestPutRequests checks the conditional headers of each Put, and that a Put
// sends one request whatever the answer.
func TestPutRequests(t *testing.T) {
	cases := map[string]struct {
		cond   objectstore.Condition
		status int
		header string
		value  string
		err    error
	}{
		"create-only":  {objectstore.CreateOnly(), http.StatusOK, "If-None-Match", "*", nil},
		"if-match":     {objectstore.IfMatch(`"v1"`), http.StatusOK, "If-Match", `"v1"`, nil},
		"412":          {objectstore.IfMatch(`"v1"`), http.StatusPreconditionFailed, "If-Match", `"v1"`, objectstore.ErrPreconditionFailed},
		"409":          {objectstore.CreateOnly(), http.StatusConflict, "If-None-Match", "*", objectstore.ErrPreconditionFailed},
		"503":          {objectstore.CreateOnly(), http.StatusServiceUnavailable, "If-None-Match", "*", objectstore.ErrUnknownOutcome},
		"500 if-match": {objectstore.IfMatch(`"v1"`), http.StatusInternalServerError, "If-Match", `"v1"`, objectstore.ErrUnknownOutcome},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			type request struct{ method, url, header string }
			var (
				mu   sync.Mutex
				reqs []request
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				reqs = append(reqs, request{r.Method, r.URL.String(), r.Header.Get(c.header)})
				mu.Unlock()
				w.Header().Set("ETag", `"v2"`)
				w.WriteHeader(c.status)
			}))
			defer srv.Close()
			cfg := aws.Config{Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("id", "secret", "")}
			s := New(cfg, "bkt", func(o *s3.Options) { o.BaseEndpoint = aws.String(srv.URL); o.UsePathStyle = true })

			_, err := s.Put(t.Context(), "k", strings.NewReader("x"), 1, c.cond)
			if !errors.Is(err, c.err) || (c.err == nil && err != nil) {
				t.Fatalf("Put = %v, want %v", err, c.err)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(reqs) != 1 {
				t.Fatalf("%d requests, want 1", len(reqs))
			}
			if r := reqs[0]; r.method != http.MethodPut || r.header != c.value {
				t.Fatalf("%s %s: %s = %q, want %q", r.method, r.url, c.header, r.header, c.value)
			}
		})
	}
}
