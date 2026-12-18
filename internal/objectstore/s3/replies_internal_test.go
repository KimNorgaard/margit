package s3

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/KimNorgaard/margit/internal/objectstore"
)

// bodies counts the reply bodies that nobody closed.
type bodies struct {
	http.RoundTripper
	open atomic.Int32
}

func (b *bodies) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := b.RoundTripper.RoundTrip(r)
	if err == nil {
		b.open.Add(1)
		resp.Body = &body{ReadCloser: resp.Body, open: &b.open}
	}
	return resp, err
}

type body struct {
	io.ReadCloser
	once sync.Once
	open *atomic.Int32
}

func (b *body) Close() error {
	b.once.Do(func() { b.open.Add(-1) })
	return b.ReadCloser.Close()
}

// newServer answers each request with the next reply, the last one over and
// over. It returns a store without retries and the requests so far, and checks
// at the end that every reply body was closed.
func newServer(t *testing.T, replies ...http.HandlerFunc) (*Store, func() []*http.Request) {
	t.Helper()
	var mu sync.Mutex
	var reqs []*http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reqs = append(reqs, r)
		reply := replies[min(len(reqs), len(replies))-1]
		mu.Unlock()
		reply(w, r)
	}))
	t.Cleanup(srv.Close)
	b := &bodies{RoundTripper: http.DefaultTransport}
	t.Cleanup(func() {
		if n := b.open.Load(); n != 0 {
			t.Errorf("%d reply bodies left open", n)
		}
	})
	cfg := aws.Config{Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("id", "secret", "")}
	s := New(cfg, "bkt", func(o *s3.Options) {
		o.BaseEndpoint = aws.String(srv.URL)
		o.UsePathStyle = true
		o.Retryer = aws.NopRetryer{}
		o.HTTPClient = &http.Client{Transport: b}
	})
	return s, func() []*http.Request {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(reqs)
	}
}

// s3Error replies with status and S3's error code, or no body for an empty code.
func s3Error(status int, code string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		if code != "" {
			_, _ = fmt.Fprintf(w, "<Error><Code>%s</Code><Message>m</Message></Error>", code)
		}
	}
}

func reply(text string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, text) }
}

// Only NoSuchKey means that the object doesn't exist. A missing bucket must
// not look like a missing repository.
func TestGetErrors(t *testing.T) {
	for name, c := range map[string]struct {
		reply   http.HandlerFunc
		missing bool
	}{
		"NoSuchKey":    {s3Error(http.StatusNotFound, "NoSuchKey"), true},
		"NoSuchBucket": {s3Error(http.StatusNotFound, "NoSuchBucket"), false},
		"bare 404":     {s3Error(http.StatusNotFound, ""), false},
		"403":          {s3Error(http.StatusForbidden, "AccessDenied"), false},
		"no ETag":      {reply("hello"), false},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := newServer(t, c.reply)
			_, err := s.Get(t.Context(), "k", "")
			if err == nil || errors.Is(err, objectstore.ErrNotFound) != c.missing {
				t.Errorf("Get = %v, want ErrNotFound %v", err, c.missing)
			}
		})
	}
}

func TestGetCondition(t *testing.T) {
	s, reqs := newServer(t, s3Error(http.StatusNotModified, ""))
	if _, err := s.Get(t.Context(), "k", `"v1"`); !errors.Is(err, objectstore.ErrNotModified) {
		t.Errorf("Get = %v, want ErrNotModified", err)
	}
	if _, err := s.Get(t.Context(), "k", ""); err == nil {
		t.Error("Get without a version accepted a 304")
	}
	r := reqs()
	if got := r[0].Header.Get("If-None-Match"); got != `"v1"` {
		t.Errorf("If-None-Match = %q", got)
	}
	if _, ok := r[1].Header["If-None-Match"]; ok {
		t.Error("Get without a version sent If-None-Match")
	}
}

// NoSuchKey answers an If-Match on a missing key, so the write didn't happen.
// It says nothing about a create, and a missing bucket says nothing at all.
func TestPutNotFound(t *testing.T) {
	for name, c := range map[string]struct {
		cond objectstore.Condition
		code string
		want error
	}{
		"if-match":                 {objectstore.IfMatch(`"v1"`), "NoSuchKey", objectstore.ErrPreconditionFailed},
		"create-only":              {objectstore.CreateOnly(), "NoSuchKey", objectstore.ErrUnknownOutcome},
		"if-match, missing bucket": {objectstore.IfMatch(`"v1"`), "NoSuchBucket", objectstore.ErrUnknownOutcome},
		"if-match, bare 404":       {objectstore.IfMatch(`"v1"`), "", objectstore.ErrUnknownOutcome},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := newServer(t, s3Error(http.StatusNotFound, c.code))
			if _, err := s.Put(t.Context(), "k", strings.NewReader("x"), 1, c.cond); !errors.Is(err, c.want) {
				t.Errorf("Put = %v, want %v", err, c.want)
			}
		})
	}
}

// Calls with bad arguments fail before they send a request.
func TestInvalid(t *testing.T) {
	s, reqs := newServer(t, reply(""))
	put := func(key string, size int64, cond objectstore.Condition) error {
		_, err := s.Put(t.Context(), key, strings.NewReader("xx"), size, cond)
		return err
	}
	_, getErr := s.Get(t.Context(), "", "")
	for name, c := range map[string]struct{ got, want error }{
		"get key":       {getErr, objectstore.ErrInvalidKey},
		"delete key":    {s.Delete(t.Context(), ""), objectstore.ErrInvalidKey},
		"put key":       {put("", 2, objectstore.CreateOnly()), objectstore.ErrInvalidKey},
		"put condition": {put("k", 2, objectstore.Condition{}), objectstore.ErrInvalidCondition},
		"put too short": {put("k", 3, objectstore.CreateOnly()), objectstore.ErrUnknownOutcome},
		"put too long":  {put("k", 1, objectstore.CreateOnly()), objectstore.ErrUnknownOutcome},
	} {
		if !errors.Is(c.got, c.want) {
			t.Errorf("%s: %v, want %v", name, c.got, c.want)
		}
	}
	if n := len(reqs()); n != 0 {
		t.Errorf("%d requests, want none", n)
	}
}

func page(next string, keys ...string) http.HandlerFunc {
	var b strings.Builder
	fmt.Fprintf(&b, "<ListBucketResult><IsTruncated>%v</IsTruncated>", next != "")
	if next != "" {
		fmt.Fprintf(&b, "<NextContinuationToken>%s</NextContinuationToken>", next)
	}
	for _, k := range keys {
		fmt.Fprintf(&b, `<Contents><Key>%s</Key><LastModified>2026-12-10T10:00:00Z</LastModified><Size>3</Size><ETag>"e"</ETag></Contents>`, k)
	}
	b.WriteString("</ListBucketResult>")
	return reply(b.String())
}

func TestListPages(t *testing.T) {
	s, reqs := newServer(t, page("t1", "p/a"), page("t2", "p/b"), page("", "p/c"))
	var got []string
	for e, err := range s.List(t.Context(), "p/", "/") {
		if err != nil {
			t.Fatal(err)
		}
		if e.Size != 3 || e.Version != `"e"` || e.LastModified.Hour() != 10 || e.IsPrefix {
			t.Errorf("entry %+v", e)
		}
		got = append(got, e.Key)
	}
	if want := []string{"p/a", "p/b", "p/c"}; !slices.Equal(got, want) {
		t.Errorf("List = %q, want %q", got, want)
	}
	for i, token := range []string{"", "t1", "t2"} {
		q := reqs()[i].URL.Query()
		if q.Get("prefix") != "p/" || q.Get("delimiter") != "/" || q.Has("start-after") || q.Get("continuation-token") != token {
			t.Errorf("query %d: %v", i, q)
		}
	}

	s, reqs = newServer(t, page(""))
	for _, err := range s.ListAfter(t.Context(), "p/", "p/a") {
		t.Errorf("empty listing yielded %v", err)
	}
	if q := reqs()[0].URL.Query(); q.Get("start-after") != "p/a" || q.Has("delimiter") {
		t.Errorf("ListAfter query: %v", q)
	}
}

// A listing that fails on any page ends with an error. GC deletes what a
// complete listing doesn't name.
func TestListFails(t *testing.T) {
	for name, replies := range map[string][]http.HandlerFunc{
		"first page":  {s3Error(http.StatusForbidden, "AccessDenied")},
		"second page": {page("t1", "a"), s3Error(http.StatusForbidden, "AccessDenied")},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := newServer(t, replies...)
			entries, errs := 0, 0
			for _, err := range s.List(t.Context(), "", "") {
				if err != nil {
					errs++
				} else {
					entries++
				}
			}
			if errs != 1 || entries != len(replies)-1 {
				t.Errorf("%d entries and %d errors, want %d and 1", entries, errs, len(replies)-1)
			}
		})
	}
}

func TestListEarlyStop(t *testing.T) {
	s, reqs := newServer(t, page("t", "a", "b"))
	for _, err := range s.List(t.Context(), "", "") {
		if err != nil {
			t.Fatal(err)
		}
		break
	}
	if n := len(reqs()); n != 1 {
		t.Errorf("%d requests after stopping on the first entry", n)
	}
}

func TestDelete(t *testing.T) {
	for name, c := range map[string]struct {
		reply http.HandlerFunc
		ok    bool
	}{
		"204":          {s3Error(http.StatusNoContent, ""), true},
		"NoSuchKey":    {s3Error(http.StatusNotFound, "NoSuchKey"), true},
		"NoSuchBucket": {s3Error(http.StatusNotFound, "NoSuchBucket"), false},
		"403":          {s3Error(http.StatusForbidden, "AccessDenied"), false},
	} {
		t.Run(name, func(t *testing.T) {
			s, reqs := newServer(t, c.reply)
			if err := s.Delete(t.Context(), "a/b"); (err == nil) != c.ok {
				t.Errorf("Delete = %v, want success %v", err, c.ok)
			}
			if r := reqs()[0]; r.Method != http.MethodDelete || r.URL.Path != "/bkt/a/b" {
				t.Errorf("request %s %s", r.Method, r.URL)
			}
		})
	}
}

// A body that can't seek fails the Put before it sends a request.
func TestPutSeekFails(t *testing.T) {
	for n := range 3 {
		s, reqs := newServer(t, reply(""))
		b := &badSeeker{Reader: strings.NewReader("x"), left: n}
		if _, err := s.Put(t.Context(), "k", b, 1, objectstore.CreateOnly()); !errors.Is(err, errSeek) || len(reqs()) != 0 {
			t.Errorf("seek %d: Put = %v after %d requests, want errSeek and none", n, err, len(reqs()))
		}
	}
}

var errSeek = errors.New("seek")

// badSeeker fails every Seek after the first left ones.
type badSeeker struct {
	*strings.Reader
	left int
}

func (b *badSeeker) Seek(offset int64, whence int) (int64, error) {
	if b.left == 0 {
		return 0, errSeek
	}
	b.left--
	return b.Reader.Seek(offset, whence)
}
