package gcs_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/gcs"
)

// canned is a transport that answers each request with the next reply, the
// last one over and over. It counts the bodies nobody closed.
type canned struct {
	replies []cannedReply
	reqs    []*http.Request
	open    int
}

// cannedReply is a connection error when status is 0. length -1 leaves out the
// Content-Length.
type cannedReply struct {
	status int
	body   string
	gen    string
	length int64
}

var errConn = errors.New("connection reset")

func (c *canned) RoundTrip(r *http.Request) (*http.Response, error) {
	c.reqs = append(c.reqs, r)
	a := c.replies[min(len(c.reqs), len(c.replies))-1]
	if a.status == 0 {
		return nil, errConn
	}
	c.open++
	resp := &http.Response{
		StatusCode: a.status, Status: fmt.Sprint(a.status), Header: http.Header{}, Request: r,
		Body: &cannedBody{Reader: strings.NewReader(a.body), c: c}, ContentLength: int64(len(a.body)),
	}
	if a.length != 0 {
		resp.ContentLength = a.length
	}
	if a.gen != "" {
		resp.Header.Set("X-Goog-Generation", a.gen)
	}
	return resp, nil
}

type cannedBody struct {
	io.Reader
	c      *canned
	closed bool
}

func (b *cannedBody) Close() error {
	if !b.closed {
		b.closed = true
		b.c.open--
	}
	return nil
}

func cannedStore(replies ...cannedReply) (*canned, *gcs.Store) {
	c := &canned{replies: replies}
	return c, gcs.New(&http.Client{Transport: c}, "http://store.invalid", "bkt")
}

// A body left open keeps its connection out of the pool.
func TestBodiesClosed(t *testing.T) {
	get := func(v objectstore.Version) func(context.Context, *gcs.Store) {
		return func(ctx context.Context, s *gcs.Store) {
			if o, err := s.Get(ctx, "k", v); err == nil {
				_ = o.Body.Close()
			}
		}
	}
	list := func(ctx context.Context, s *gcs.Store) {
		for _, err := range s.List(ctx, "", "") {
			_ = err // Only the bodies matter.
		}
	}
	put := func(ctx context.Context, s *gcs.Store) {
		_, _ = s.Put(ctx, "k", strings.NewReader("x"), 1, objectstore.CreateOnly())
	}
	del := func(ctx context.Context, s *gcs.Store) { _ = s.Delete(ctx, "k") }
	for name, c := range map[string]struct {
		call  func(context.Context, *gcs.Store)
		reply cannedReply
	}{
		"get":                   {get(""), cannedReply{status: 200, body: "x", gen: "1"}},
		"get 304":               {get("1"), cannedReply{status: 304}},
		"get same generation":   {get("1"), cannedReply{status: 200, body: "x", gen: "1"}},
		"get bad generation":    {get(""), cannedReply{status: 200, body: "x", gen: "x"}},
		"get without a length":  {get(""), cannedReply{status: 200, body: "x", gen: "1", length: -1}},
		"get 404":               {get(""), cannedReply{status: 404}},
		"get 403":               {get(""), cannedReply{status: 403}},
		"get 503, with retries": {get(""), cannedReply{status: 503, body: "busy"}},
		"put":                   {put, cannedReply{status: 200, body: `{"generation":"1"}`}},
		"put 412":               {put, cannedReply{status: 412}},
		"put 500":               {put, cannedReply{status: 500}},
		"list":                  {list, cannedReply{status: 200, body: `{"kind":"storage#objects"}`}},
		"list 403":              {list, cannedReply{status: 403}},
		"list bad reply":        {list, cannedReply{status: 200, body: "{"}},
		"delete":                {del, cannedReply{status: 204}},
		"delete 403":            {del, cannedReply{status: 403}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tr, s := cannedStore(c.reply)
				c.call(t.Context(), s)
				if tr.open != 0 || len(tr.reqs) == 0 {
					t.Errorf("%d bodies left open after %d requests", tr.open, len(tr.reqs))
				}
			})
		})
	}
}

// The waits double from 100 ms, and three retries follow the first request.
func TestRetryWaits(t *testing.T) {
	for name, c := range map[string]struct {
		reply cannedReply
		reqs  int
		waits time.Duration
	}{
		"500":              {cannedReply{status: 500}, 4, 700 * time.Millisecond},
		"599":              {cannedReply{status: 599}, 4, 700 * time.Millisecond},
		"429":              {cannedReply{status: 429}, 4, 700 * time.Millisecond},
		"connection error": {cannedReply{}, 4, 700 * time.Millisecond},
		"499":              {cannedReply{status: 499}, 1, 0},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tr, s := cannedStore(c.reply)
				start := time.Now()
				if err := s.Delete(t.Context(), "k"); err == nil {
					t.Error("Delete succeeded")
				}
				if len(tr.reqs) != c.reqs || time.Since(start) != c.waits {
					t.Errorf("%d requests in %v, want %d in %v", len(tr.reqs), time.Since(start), c.reqs, c.waits)
				}
			})
		})
	}
}

func TestRetryWaitEndsWithContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr, s := cannedStore(cannedReply{status: 503})
		ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
		defer cancel()
		start := time.Now()
		if err := s.Delete(ctx, "k"); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Delete = %v, want DeadlineExceeded", err)
		}
		if time.Since(start) != 150*time.Millisecond || len(tr.reqs) != 2 {
			t.Errorf("Delete took %v and %d requests, want 150ms and 2", time.Since(start), len(tr.reqs))
		}
	})
}

// startOffset includes the key itself, and a key with the same start isn't it.
func TestListAfterSkipsKey(t *testing.T) {
	const items = `{"kind":"storage#objects","items":[` +
		`{"name":"p/a","size":"1","generation":"1","updated":"2026-12-10T10:00:00Z"},` +
		`{"name":"p/ab","size":"1","generation":"1","updated":"2026-12-10T10:00:00Z"}]}`
	tr, s := cannedStore(cannedReply{status: 200, body: items})
	var got []string
	for e, err := range s.ListAfter(t.Context(), "p/", "p/a") {
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, e.Key)
	}
	if len(got) != 1 || got[0] != "p/ab" {
		t.Errorf("ListAfter = %q, want p/ab", got)
	}
	if q := tr.reqs[0].URL.Query(); q.Get("startOffset") != "p/a" || q.Has("delimiter") {
		t.Errorf("query %v", q)
	}
}

// A listing that fails on a later page ends with an error. GC deletes what a
// complete listing doesn't name.
func TestListSecondPageFails(t *testing.T) {
	_, s := cannedStore(
		cannedReply{status: 200, body: `{"kind":"storage#objects","prefixes":["a/"],"nextPageToken":"t"}`},
		cannedReply{status: 403},
	)
	entries, errs := 0, 0
	for _, err := range s.List(t.Context(), "", "/") {
		if err != nil {
			errs++
		} else {
			entries++
		}
	}
	if entries != 1 || errs != 1 {
		t.Errorf("%d entries and %d errors, want 1 and 1", entries, errs)
	}
}

func TestPutSize(t *testing.T) {
	for _, c := range []struct {
		offset, size int64
		ok           bool
	}{{0, 3, true}, {1, 2, true}, {3, 0, true}, {0, 2, false}, {0, 4, false}, {1, 3, false}} {
		tr, s := cannedStore(cannedReply{status: 200, body: `{"generation":"1"}`})
		body := strings.NewReader("abc")
		if _, err := body.Seek(c.offset, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		_, err := s.Put(t.Context(), "k", body, c.size, objectstore.CreateOnly())
		if (err == nil) != c.ok || (len(tr.reqs) == 1) != c.ok {
			t.Errorf("Put of %d bytes at %d = %v after %d requests, want success %v", c.size, c.offset, err, len(tr.reqs), c.ok)
		}
	}
	for n := range 3 {
		tr, s := cannedStore(cannedReply{status: 200, body: `{"generation":"1"}`})
		b := &badSeeker{Reader: strings.NewReader("x"), left: n}
		if _, err := s.Put(t.Context(), "k", b, 1, objectstore.CreateOnly()); !errors.Is(err, errSeek) || len(tr.reqs) != 0 {
			t.Errorf("seek %d: Put = %v after %d requests, want errSeek and none", n, err, len(tr.reqs))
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

// The message in an error comes from GCS's JSON when there is one.
func TestErrorMessage(t *testing.T) {
	for body, want := range map[string]string{
		`{"error":{"message":"no such thing"}}`: "403: no such thing",
		`{"error":{}}`:                          `403: {"error":{}}`,
		" plain text\n":                         "403: plain text",
	} {
		_, s := cannedStore(cannedReply{status: 403, body: body})
		if err := s.Delete(t.Context(), "k"); err == nil || !strings.HasSuffix(err.Error(), want) {
			t.Errorf("body %q: %v, want suffix %q", body, err, want)
		}
	}
}

// An empty object has a Content-Length of 0, which isn't a missing one.
func TestGetEmpty(t *testing.T) {
	_, s := cannedStore(cannedReply{status: 200, gen: "1"})
	o, err := s.Get(t.Context(), "k", "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = o.Body.Close() }()
	if b, err := io.ReadAll(o.Body); err != nil || len(b) != 0 || o.Size != 0 {
		t.Errorf("read %q, %v with size %d, want an empty object", b, err, o.Size)
	}
}
