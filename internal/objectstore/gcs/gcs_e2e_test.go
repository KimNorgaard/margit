//go:build e2e

package gcs_test

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2/google"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/gcs"
	"github.com/KimNorgaard/margit/internal/objectstore/objectstoretest"
)

// endpoint returns the local fake-gcs-server from compose.yaml.
func endpoint() string {
	if e := os.Getenv("MARGIT_TEST_GCS_ENDPOINT"); e != "" {
		return e
	}
	return "http://127.0.0.1:4443"
}

// target is an empty bucket and how to reach it.
type target struct {
	client           *http.Client
	endpoint, bucket string
}

func (b target) store() *gcs.Store { return gcs.New(b.client, b.endpoint, b.bucket) }

// newBucket returns an empty bucket on the local server. If
// MARGIT_TEST_GCS_BUCKET is set, it empties and returns that bucket on real
// GCS instead, so tests that use it must not run in parallel.
func newBucket(t *testing.T) target {
	t.Helper()
	if name := os.Getenv("MARGIT_TEST_GCS_BUCKET"); name != "" {
		return realBucket(t, name)
	}
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	name := "test-" + hex.EncodeToString(b)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint()+"/storage/v1/b",
		bytes.NewReader([]byte(`{"name":"`+name+`"}`)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create bucket: %s", resp.Status)
	}
	return target{http.DefaultClient, endpoint(), name}
}

// testName matches test as a word, so "margit-attestations" doesn't pass.
var testName = regexp.MustCompile(`(^|[-_.])test([-_.]|$)`)

func realBucket(t *testing.T, name string) target {
	t.Helper()
	// Every object in the bucket is deleted below.
	if !testName.MatchString(name) {
		t.Fatalf("MARGIT_TEST_GCS_BUCKET=%q: the name must contain the word \"test\", because the tests empty the bucket", name)
	}
	client, err := google.DefaultClient(t.Context(), "https://www.googleapis.com/auth/devstorage.read_write")
	if err != nil {
		t.Fatalf("credentials: %v", err)
	}
	client.Transport = throttled{t: t, next: client.Transport}
	b := target{client, "https://storage.googleapis.com", name}
	s := b.store()
	for e, err := range s.List(t.Context(), "", "") {
		if err != nil {
			t.Fatalf("empty bucket: %v", err)
		}
		if err := s.Delete(t.Context(), e.Key); err != nil {
			t.Fatalf("empty bucket: %v", err)
		}
	}
	return b
}

// throttled makes the contract suite fit real GCS. GCS answers 429 when one
// object name is written more than about once per second, and the suite
// expects every losing writer to get a 412. GCS doesn't apply a write it
// throttles, so sending it again is safe here. The store itself must not.
type throttled struct {
	t    *testing.T
	next http.RoundTripper
}

func (c throttled) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodGet {
		// ConcurrentReaders polls until its writer is done, which would use
		// up a test project's daily request quota.
		time.Sleep(time.Second)
		return c.next.RoundTrip(r)
	}
	body, err := io.ReadAll(r.Body)
	_ = r.Body.Close()
	if err != nil {
		return nil, err
	}
	for wait := 500 * time.Millisecond; ; wait *= 2 {
		again := r.Clone(r.Context())
		again.Body = io.NopCloser(bytes.NewReader(body))
		resp, err := c.next.RoundTrip(again)
		if err != nil || resp.StatusCode != http.StatusTooManyRequests || wait > 8*time.Second {
			return resp, err
		}
		_ = resp.Body.Close()
		c.t.Logf("%s throttled, sending it again in %v", r.Method, wait)
		time.Sleep(wait)
	}
}

func TestContract(t *testing.T) {
	objectstoretest.Run(t, func(t *testing.T) objectstoretest.Store {
		t.Helper()
		return newBucket(t).store()
	})
}

func TestProbe(t *testing.T) {
	if err := objectstore.Probe(t.Context(), newBucket(t).store()); err != nil {
		t.Fatalf("Probe: %v", err)
	}
}

var errLostReply = errors.New("reply lost")

// loseReplies forwards each request and, when the server applied it, discards
// the reply and returns errLostReply.
type loseReplies struct {
	next http.RoundTripper
	sent atomic.Int32
}

func (l *loseReplies) RoundTrip(r *http.Request) (*http.Response, error) {
	l.sent.Add(1)
	resp, err := l.next.RoundTrip(r)
	if err != nil || resp.StatusCode != http.StatusOK {
		return resp, err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return nil, errLostReply
}

// TestLostReply is the case from docs/prior-art.md: the store applies a
// conditional write but the client never learns the outcome.
func TestLostReply(t *testing.T) {
	b := newBucket(t)
	s := b.store()
	next := b.client.Transport
	if next == nil {
		next = http.DefaultTransport
	}

	cond := objectstore.CreateOnly()
	for _, body := range []string{"v1", "v2"} {
		lossy := &loseReplies{next: next}
		_, err := gcs.New(&http.Client{Transport: lossy}, b.endpoint, b.bucket).
			Put(t.Context(), "k", strings.NewReader(body), int64(len(body)), cond)
		if !errors.Is(err, objectstore.ErrUnknownOutcome) || !errors.Is(err, errLostReply) {
			t.Fatalf("Put %s with a lost reply: got %v, want ErrUnknownOutcome from the lost reply", body, err)
		}
		if n := lossy.sent.Load(); n != 1 {
			t.Errorf("Put %s sent %d requests, want 1", body, n)
		}
		o, err := s.Get(t.Context(), "k", "")
		if err != nil {
			t.Fatalf("Get after a lost reply: %v", err)
		}
		got, err := io.ReadAll(o.Body)
		_ = o.Body.Close()
		if err != nil || string(got) != body {
			t.Fatalf("body = %q, err %v, want %q, because the store applied the write", got, err, body)
		}
		cond = objectstore.IfMatch(o.Version)
	}
}
