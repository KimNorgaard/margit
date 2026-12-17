package s3

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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
	at := aws.Time(time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC))
	objects := []types.Object{{Key: aws.String("a-c"), LastModified: at}, {Key: aws.String("a0"), LastModified: at}, {Key: aws.String("b"), LastModified: at}}
	prefixes := []types.CommonPrefix{{Prefix: aws.String("a/")}, {Prefix: aws.String("c/")}}
	entries, err := merge(objects, prefixes)
	if err != nil {
		t.Fatal(err)
	}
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

// TestListIncomplete checks that List fails on a reply that GC would misread:
// one that looks like the last page but isn't, and a key without a time.
func TestListIncomplete(t *testing.T) {
	const key = "<Contents><Key>k</Key><LastModified>2026-12-10T10:00:00Z</LastModified></Contents>"
	for name, c := range map[string]struct {
		body string
		ok   bool
	}{
		"complete":                 {"<ListBucketResult><IsTruncated>false</IsTruncated>" + key + "</ListBucketResult>", true},
		"truncated without token":  {"<ListBucketResult><IsTruncated>true</IsTruncated>" + key + "</ListBucketResult>", false},
		"repeated token":           {"<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>t</NextContinuationToken>" + key + "</ListBucketResult>", false},
		"no IsTruncated":           {"<ListBucketResult>" + key + "</ListBucketResult>", false},
		"empty body":               {"", false},
		"HTML":                     {"<html><body>hi</body></html>", false},
		"key without LastModified": {"<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>k</Key></Contents></ListBucketResult>", false},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, c.body)
			}))
			defer srv.Close()
			cfg := aws.Config{Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("id", "secret", "")}
			s := New(cfg, "bkt", func(o *s3.Options) { o.BaseEndpoint = aws.String(srv.URL); o.UsePathStyle = true })

			var last error
			for _, err := range s.List(t.Context(), "", "") {
				last = err
			}
			if (last == nil) != c.ok {
				t.Fatalf("List ended with %v, want ok=%v", last, c.ok)
			}
		})
	}
}

// TestGetReplies checks that Get fails on a reply that doesn't answer it.
func TestGetReplies(t *testing.T) {
	const cond objectstore.Version = `"v1"`
	for name, c := range map[string]struct {
		ifNoneMatch objectstore.Version
		reply       string
		get, read   error // errAny matches any error but ErrNotModified.
	}{
		"complete":                {"", "HTTP/1.1 200 OK\r\nETag: \"v\"\r\nContent-Length: 5\r\n\r\nhello", nil, nil},
		"cut short":               {"", "HTTP/1.1 200 OK\r\nETag: \"v\"\r\nContent-Length: 5\r\n\r\nhel", nil, io.ErrUnexpectedEOF},
		"no Content-Length":       {"", "HTTP/1.0 200 OK\r\nETag: \"v\"\r\n\r\nhel", errAny, nil},
		"no ETag":                 {"", "HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nhello", errAny, nil},
		"304":                     {cond, "HTTP/1.1 304 Not Modified\r\n\r\n", objectstore.ErrNotModified, nil},
		"304 without a condition": {"", "HTTP/1.1 304 Not Modified\r\n\r\n", errAny, nil},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				conn, buf, err := http.NewResponseController(w).Hijack()
				if err != nil {
					return
				}
				_, _ = buf.WriteString(c.reply)
				_ = buf.Flush()
				_ = conn.Close()
			}))
			defer srv.Close()
			cfg := aws.Config{Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("id", "secret", "")}
			s := New(cfg, "bkt", func(o *s3.Options) {
				o.BaseEndpoint = aws.String(srv.URL)
				o.UsePathStyle = true
				o.Retryer = aws.NopRetryer{}
			})

			o, err := s.Get(t.Context(), "k", c.ifNoneMatch)
			switch {
			case errors.Is(c.get, errAny):
				if err == nil || errors.Is(err, objectstore.ErrNotModified) {
					t.Fatalf("Get = %v, want another error than ErrNotModified", err)
				}
				return
			case !errors.Is(err, c.get):
				t.Fatalf("Get = %v, want %v", err, c.get)
			case err != nil:
				return
			}
			defer func() { _ = o.Body.Close() }()
			if b, err := io.ReadAll(o.Body); !errors.Is(err, c.read) {
				t.Fatalf("read %q, %v, want %v", b, err, c.read)
			}
		})
	}
}

var errAny = errors.New("any")

// TestPutRedirect checks that a redirected upload is sent once and isn't a
// success.
func TestPutRedirect(t *testing.T) {
	for _, code := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect} {
		var reqs atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if reqs.Add(1) == 1 {
				http.Redirect(w, r, "/elsewhere", code)
				return
			}
			w.Header().Set("ETag", `"v"`)
		}))
		t.Cleanup(srv.Close)
		cfg := aws.Config{Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("id", "secret", "")}
		s := New(cfg, "bkt", func(o *s3.Options) { o.BaseEndpoint = aws.String(srv.URL); o.UsePathStyle = true })

		_, err := s.Put(t.Context(), "k", strings.NewReader("x"), 1, objectstore.CreateOnly())
		if !errors.Is(err, objectstore.ErrUnknownOutcome) || reqs.Load() != 1 {
			t.Errorf("%d: Put = %v after %d requests, want ErrUnknownOutcome after one", code, err, reqs.Load())
		}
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
