package gcs_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/gcs"
)

// server records requests and answers each with the next reply. The last
// reply repeats.
type server struct {
	mu      sync.Mutex
	replies []http.HandlerFunc
	reqs    []*http.Request
	bodies  []string
}

func newServer(t *testing.T, replies ...http.HandlerFunc) (*server, *gcs.Store) {
	t.Helper()
	s := &server{replies: replies}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.reqs = append(s.reqs, r)
		s.bodies = append(s.bodies, string(b))
		reply := s.replies[min(len(s.reqs), len(s.replies))-1]
		s.mu.Unlock()
		reply(w, r)
	}))
	t.Cleanup(ts.Close)
	return s, gcs.New(ts.Client(), ts.URL+"/", "bkt")
}

func (s *server) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.reqs)
}

func status(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(code)
		_, _ = fmt.Fprintf(w, `{"error":{"code":%d,"message":"status %d"}}`, code, code)
	}
}

func object(gen, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Goog-Generation", gen)
		_, _ = io.WriteString(w, body)
	}
}

func uploaded(gen string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"name":"k","generation":%q}`, gen)
	}
}

// drop closes the connection without a reply, after reading the request.
func drop(w http.ResponseWriter, _ *http.Request) {
	c, _, err := http.NewResponseController(w).Hijack()
	if err == nil {
		_ = c.Close()
	}
}

func TestGet(t *testing.T) {
	srv, s := newServer(t, object("17", "hello"))
	o, err := s.Get(t.Context(), "a/b+c", "")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	b, _ := io.ReadAll(o.Body)
	if string(b) != "hello" || o.Size != 5 || o.Version != "17" {
		t.Fatalf("Get = %q, size %d, version %q", b, o.Size, o.Version)
	}
	r := srv.reqs[0]
	if r.Method != http.MethodGet || r.URL.EscapedPath() != "/storage/v1/b/bkt/o/a%2Fb+c" || r.URL.Query().Get("alt") != "media" {
		t.Fatalf("request %s %s", r.Method, r.URL)
	}
	if r.URL.Query().Has("ifGenerationNotMatch") {
		t.Fatal("unconditional Get sent ifGenerationNotMatch")
	}
}

func TestGetStoredContentLength(t *testing.T) {
	_, s := newServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Goog-Generation", "3")
		w.Header().Set("X-Goog-Stored-Content-Length", "5")
		// Flushing before the body forces a chunked reply without Content-Length.
		w.WriteHeader(http.StatusOK)
		_ = http.NewResponseController(w).Flush()
		_, _ = io.WriteString(w, "hello")
	})
	o, err := s.Get(t.Context(), "k", "")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if o.Size != 5 {
		t.Fatalf("Size = %d, want 5", o.Size)
	}
}

// TestGetTruncated checks that a body cut short fails when the end of the
// connection is all that marks its end.
func TestGetTruncated(t *testing.T) {
	_, s := newServer(t, func(w http.ResponseWriter, _ *http.Request) {
		c, buf, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		_, _ = buf.WriteString("HTTP/1.0 200 OK\r\nX-Goog-Generation: 3\r\nX-Goog-Stored-Content-Length: 5\r\n\r\nhel")
		_ = buf.Flush()
		_ = c.Close()
	})
	o, err := s.Get(t.Context(), "k", "")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if b, err := io.ReadAll(o.Body); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("read %q, %v, want io.ErrUnexpectedEOF", b, err)
	}
}

// TestPutRedirect checks that a redirected upload is sent once and isn't a
// success.
func TestPutRedirect(t *testing.T) {
	for _, code := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect} {
		srv, s := newServer(t, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/elsewhere", code)
		}, uploaded("9"))
		_, err := s.Put(t.Context(), "k", strings.NewReader("x"), 1, objectstore.CreateOnly())
		if !errors.Is(err, objectstore.ErrUnknownOutcome) || srv.count() != 1 {
			t.Errorf("%d: Put = %v after %d requests, want ErrUnknownOutcome after one", code, err, srv.count())
		}
	}
}

func TestGetConditional(t *testing.T) {
	t.Run("304", func(t *testing.T) {
		srv, s := newServer(t, status(http.StatusNotModified))
		if _, err := s.Get(t.Context(), "k", "17"); !errors.Is(err, objectstore.ErrNotModified) {
			t.Fatalf("got %v, want ErrNotModified", err)
		}
		if got := srv.reqs[0].URL.Query().Get("ifGenerationNotMatch"); got != "17" {
			t.Fatalf("ifGenerationNotMatch = %q", got)
		}
	})
	t.Run("condition ignored", func(t *testing.T) {
		_, s := newServer(t, object("17", "x"))
		if _, err := s.Get(t.Context(), "k", "17"); !errors.Is(err, objectstore.ErrNotModified) {
			t.Fatalf("got %v, want ErrNotModified", err)
		}
	})
	t.Run("changed", func(t *testing.T) {
		_, s := newServer(t, object("18", "x"))
		o, err := s.Get(t.Context(), "k", "17")
		if err != nil || o.Version != "18" {
			t.Fatalf("got %v, %v", o, err)
		}
	})
	t.Run("not a generation", func(t *testing.T) {
		srv, s := newServer(t, object("17", "x"))
		if _, err := s.Get(t.Context(), "k", "017"); err != nil {
			t.Fatalf("Get: %v", err)
		}
		if srv.reqs[0].URL.Query().Has("ifGenerationNotMatch") {
			t.Fatal("sent a version that isn't a generation")
		}
	})
}

func TestGetErrors(t *testing.T) {
	t.Run("not found", func(t *testing.T) {
		_, s := newServer(t, status(http.StatusNotFound))
		if _, err := s.Get(t.Context(), "k", ""); !errors.Is(err, objectstore.ErrNotFound) {
			t.Fatalf("got %v, want ErrNotFound", err)
		}
	})
	t.Run("forbidden", func(t *testing.T) {
		srv, s := newServer(t, status(http.StatusForbidden))
		_, err := s.Get(t.Context(), "k", "")
		if err == nil || errors.Is(err, objectstore.ErrNotFound) || !strings.Contains(err.Error(), "status 403") {
			t.Fatalf("got %v", err)
		}
		if srv.count() != 1 {
			t.Fatalf("%d requests, want no retry of a 403", srv.count())
		}
	})
	t.Run("304 without a condition", func(t *testing.T) {
		_, s := newServer(t, status(http.StatusNotModified))
		for _, v := range []objectstore.Version{"", "not a generation"} {
			if _, err := s.Get(t.Context(), "k", v); err == nil || errors.Is(err, objectstore.ErrNotModified) {
				t.Fatalf("Get with version %q = %v, want another error than ErrNotModified", v, err)
			}
		}
	})
	t.Run("no length", func(t *testing.T) {
		_, s := newServer(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-Goog-Generation", "3")
			_ = http.NewResponseController(w).Flush()
		})
		if _, err := s.Get(t.Context(), "k", ""); err == nil {
			t.Fatal("Get accepted a reply without a length")
		}
	})
	t.Run("bad generation", func(t *testing.T) {
		_, s := newServer(t, object("0", "x"))
		if _, err := s.Get(t.Context(), "k", ""); err == nil {
			t.Fatal("Get accepted generation 0")
		}
	})
	t.Run("invalid key", func(t *testing.T) {
		srv, s := newServer(t, object("1", "x"))
		if _, err := s.Get(t.Context(), "", ""); !errors.Is(err, objectstore.ErrInvalidKey) {
			t.Fatalf("got %v, want ErrInvalidKey", err)
		}
		if srv.count() != 0 {
			t.Fatal("sent a request for an invalid key")
		}
	})
}

func TestRetries(t *testing.T) {
	t.Run("recovers", func(t *testing.T) {
		srv, s := newServer(t, status(http.StatusServiceUnavailable), status(http.StatusTooManyRequests), drop, object("1", "x"))
		if _, err := s.Get(t.Context(), "k", ""); err != nil {
			t.Fatalf("Get: %v", err)
		}
		if srv.count() != 4 {
			t.Fatalf("%d requests, want 4", srv.count())
		}
	})
	t.Run("gives up", func(t *testing.T) {
		srv, s := newServer(t, status(http.StatusInternalServerError))
		if _, err := s.Get(t.Context(), "k", ""); err == nil {
			t.Fatal("Get succeeded")
		}
		if srv.count() != 4 {
			t.Fatalf("%d requests, want 4", srv.count())
		}
	})
	t.Run("context ends", func(t *testing.T) {
		_, s := newServer(t, status(http.StatusInternalServerError))
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		if _, err := s.Get(ctx, "k", ""); err == nil {
			t.Fatal("Get succeeded")
		}
	})
}

func TestPut(t *testing.T) {
	key := "names/a+b&ifGenerationMatch=5"
	srv, s := newServer(t, uploaded("42"))
	v, err := s.Put(t.Context(), key, strings.NewReader("body"), 4, objectstore.CreateOnly())
	if err != nil || v != "42" {
		t.Fatalf("Put = %q, %v", v, err)
	}
	r := srv.reqs[0]
	q := r.URL.Query()
	if r.Method != http.MethodPost || r.URL.Path != "/upload/storage/v1/b/bkt/o" {
		t.Fatalf("request %s %s", r.Method, r.URL)
	}
	if q.Get("name") != key || q.Get("uploadType") != "media" || len(q["ifGenerationMatch"]) != 1 || q.Get("ifGenerationMatch") != "0" {
		t.Fatalf("query %v", q)
	}
	if srv.bodies[0] != "body" || r.ContentLength != 4 {
		t.Fatalf("body %q, length %d", srv.bodies[0], r.ContentLength)
	}

	if _, err := s.Put(t.Context(), "k", strings.NewReader("x"), 1, objectstore.IfMatch("42")); err != nil {
		t.Fatalf("Put IfMatch: %v", err)
	}
	if got := srv.reqs[1].URL.Query().Get("ifGenerationMatch"); got != "42" {
		t.Fatalf("ifGenerationMatch = %q, want 42", got)
	}
}

func TestPutNotAGeneration(t *testing.T) {
	for _, v := range []objectstore.Version{"0", "-1", "abc", "\"etag\"", "99999999999999999999", "017", "+17", " 17"} {
		srv, s := newServer(t, uploaded("1"))
		if _, err := s.Put(t.Context(), "k", strings.NewReader("x"), 1, objectstore.IfMatch(v)); !errors.Is(err, objectstore.ErrPreconditionFailed) {
			t.Errorf("IfMatch(%q): got %v, want ErrPreconditionFailed", v, err)
		}
		if srv.count() != 0 {
			t.Errorf("IfMatch(%q) sent a request", v)
		}
	}
}

// Put sends one request whatever happens, and only a 412 means the write
// didn't happen.
func TestPutErrors(t *testing.T) {
	tests := map[string]struct {
		reply http.HandlerFunc
		want  error
	}{
		"412":           {status(http.StatusPreconditionFailed), objectstore.ErrPreconditionFailed},
		"503":           {status(http.StatusServiceUnavailable), objectstore.ErrUnknownOutcome},
		"429":           {status(http.StatusTooManyRequests), objectstore.ErrUnknownOutcome},
		"403":           {status(http.StatusForbidden), objectstore.ErrUnknownOutcome},
		"lost reply":    {drop, objectstore.ErrUnknownOutcome},
		"bad reply":     {func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "{") }, objectstore.ErrUnknownOutcome},
		"no generation": {uploaded(""), objectstore.ErrUnknownOutcome},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			srv, s := newServer(t, tt.reply, uploaded("1"))
			if _, err := s.Put(t.Context(), "k", strings.NewReader("x"), 1, objectstore.IfMatch("7")); !errors.Is(err, tt.want) {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
			if srv.count() != 1 {
				t.Fatalf("%d requests, want 1", srv.count())
			}
		})
	}
}

func TestPutInvalid(t *testing.T) {
	srv, s := newServer(t, uploaded("1"))
	if _, err := s.Put(t.Context(), "", strings.NewReader("x"), 1, objectstore.CreateOnly()); !errors.Is(err, objectstore.ErrInvalidKey) {
		t.Errorf("invalid key: %v", err)
	}
	if _, err := s.Put(t.Context(), "k", strings.NewReader("x"), 1, objectstore.Condition{}); !errors.Is(err, objectstore.ErrInvalidCondition) {
		t.Errorf("zero condition: %v", err)
	}
	if _, err := s.Put(t.Context(), "k", strings.NewReader("xx"), 1, objectstore.CreateOnly()); !errors.Is(err, objectstore.ErrUnknownOutcome) {
		t.Errorf("wrong size: %v", err)
	}
	if srv.count() != 0 {
		t.Fatalf("%d requests, want none", srv.count())
	}
}

func TestList(t *testing.T) {
	srv, s := newServer(t,
		func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"kind":"storage#objects","items":[{"name":"p/a","size":"3","generation":"5","updated":"2026-12-10T10:00:00Z"},`+
				`{"name":"p/c","size":"1","generation":"6","updated":"2026-12-10T11:00:00Z"}],"prefixes":["p/b/"],"nextPageToken":"t1"}`)
		},
		func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"kind":"storage#objects","prefixes":["p/d/"]}`)
		},
	)
	var got []string
	for e, err := range s.List(t.Context(), "p/", "/") {
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		got = append(got, fmt.Sprintf("%s %d %s %v %s", e.Key, e.Size, e.Version, e.IsPrefix, e.LastModified.Format(time.Kitchen)))
	}
	want := []string{"p/a 3 5 false 10:00AM", "p/b/ 0  true 12:00AM", "p/c 1 6 false 11:00AM", "p/d/ 0  true 12:00AM"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("List =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	q0, q1 := srv.reqs[0].URL.Query(), srv.reqs[1].URL.Query()
	if q0.Get("prefix") != "p/" || q0.Get("delimiter") != "/" || q0.Has("pageToken") || q1.Get("pageToken") != "t1" {
		t.Fatalf("queries %v, %v", q0, q1)
	}
}

func TestListErrors(t *testing.T) {
	for name, reply := range map[string]http.HandlerFunc{
		"status":   status(http.StatusForbidden),
		"bad json": func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "{") },
		"bad size": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"kind":"storage#objects","items":[{"name":"a","size":"x","generation":"1","updated":"2026-12-10T10:00:00Z"}]}`)
		},
		"repeated page token": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"kind":"storage#objects","nextPageToken":"t"}`)
		},
		"empty object": func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "{}") },
		"null":         func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "null") },
		"other kind": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"kind":"storage#object","name":"a"}`)
		},
		"no updated time": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"kind":"storage#objects","items":[{"name":"a","size":"1","generation":"1"}]}`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, s := newServer(t, reply)
			for _, err := range s.List(t.Context(), "", "") {
				if err == nil {
					t.Fatal("List yielded an entry")
				}
				return
			}
			t.Fatal("List yielded nothing")
		})
	}
}

func TestListEarlyStop(t *testing.T) {
	srv, s := newServer(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"kind":"storage#objects","items":[{"name":"a","size":"1","generation":"1","updated":"2026-12-10T10:00:00Z"}],"prefixes":["b/"],"nextPageToken":"t"}`)
	})
	for _, err := range s.List(t.Context(), "", "") {
		if err != nil {
			t.Fatal(err)
		}
		break
	}
	if srv.count() != 1 {
		t.Fatalf("%d requests after stopping on the first entry", srv.count())
	}
}

func TestDelete(t *testing.T) {
	for _, code := range []int{http.StatusNoContent, http.StatusNotFound} {
		srv, s := newServer(t, status(code))
		if err := s.Delete(t.Context(), "a/b+c"); err != nil {
			t.Errorf("Delete with %d: %v", code, err)
		}
		if r := srv.reqs[0]; r.Method != http.MethodDelete || r.URL.EscapedPath() != "/storage/v1/b/bkt/o/a%2Fb+c" {
			t.Errorf("request %s %s", r.Method, r.URL)
		}
	}
	_, s := newServer(t, status(http.StatusForbidden))
	if err := s.Delete(t.Context(), "k"); err == nil {
		t.Error("Delete with 403 succeeded")
	}
	if err := s.Delete(t.Context(), ""); !errors.Is(err, objectstore.ErrInvalidKey) {
		t.Errorf("invalid key: %v", err)
	}
}

// TestMissingBucket sends the 404 replies of real GCS. A missing bucket must
// not look like a missing object.
func TestMissingBucket(t *testing.T) {
	const jsonBody = `{"error":{"code":404,"message":%q,"errors":[{"message":%[1]q,"domain":"global","reason":"notFound"}]}}`
	const noBucket, noObject = "The specified bucket does not exist.", "No such object: bkt/k"
	for _, c := range []struct {
		name, body string
		missing    bool // the object is missing, and the bucket isn't
	}{
		{"bucket, JSON", fmt.Sprintf(jsonBody, noBucket), false},
		{"bucket, text", noBucket, false},
		{"object, JSON", fmt.Sprintf(jsonBody, noObject), true},
		{"object, text", noObject, true},
		{"empty", "", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, s := newServer(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, c.body)
			})
			if _, err := s.Get(t.Context(), "k", ""); err == nil || errors.Is(err, objectstore.ErrNotFound) != c.missing {
				t.Errorf("Get = %v, want ErrNotFound: %v", err, c.missing)
			}
			if err := s.Delete(t.Context(), "k"); (err == nil) != c.missing {
				t.Errorf("Delete = %v, want success: %v", err, c.missing)
			}
		})
	}
}

// GCS forbids . and .., and as dot segments they could reach the bucket.
func TestDotKeys(t *testing.T) {
	srv, s := newServer(t, uploaded("1"))
	for _, key := range []string{".", ".."} {
		if _, err := s.Get(t.Context(), key, ""); !errors.Is(err, objectstore.ErrInvalidKey) {
			t.Errorf("Get(%q): %v", key, err)
		}
		if _, err := s.Put(t.Context(), key, strings.NewReader("x"), 1, objectstore.CreateOnly()); !errors.Is(err, objectstore.ErrInvalidKey) {
			t.Errorf("Put(%q): %v", key, err)
		}
		if err := s.Delete(t.Context(), key); !errors.Is(err, objectstore.ErrInvalidKey) {
			t.Errorf("Delete(%q): %v", key, err)
		}
	}
	if srv.count() != 0 {
		t.Fatalf("%d requests, want none", srv.count())
	}
}
