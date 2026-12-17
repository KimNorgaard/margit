package gcs_test

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/gcs"
)

// replies answers the first request with status, header and body and the rest
// with an empty page, so a page token in body can't make a list endless.
type replies struct {
	status int
	header http.Header
	body   []byte
	sent   bool
}

func (r *replies) RoundTrip(*http.Request) (*http.Response, error) {
	status, body := r.status, r.body
	if r.sent {
		status, body = http.StatusOK, []byte(`{"kind":"storage#objects"}`)
	}
	r.sent = true
	return &http.Response{StatusCode: status, Status: http.StatusText(status), Header: r.header, ContentLength: -1, Body: io.NopCloser(bytes.NewReader(body))}, nil
}

// FuzzReplies feeds one reply to Get, Put and List. Get and Put must return a
// numeric generation or an error, and Put one of the errors from which the WAL
// decides whether a push landed.
func FuzzReplies(f *testing.F) {
	f.Add(uint8(0), []byte(`{"generation":"12"}`), "7", "3")
	f.Add(uint8(0), []byte(`{"generation":"-1"}`), "7", "3")
	f.Add(uint8(0), []byte(`{"kind":"storage#objects","generation":"1","items":[{"name":"k/a","size":"3","generation":"1","updated":"2026-01-02T03:04:05Z"}],"prefixes":["k/b/"],"nextPageToken":"t"}`), "7", "3")
	f.Add(uint8(0), []byte(`{"kind":"storage#objects","items":[{"name":"k/a","size":"x"}]}`), "7", "3")
	f.Add(uint8(0), []byte(`{`), "7", "3")
	f.Add(uint8(1), []byte(`{"error":{"message":"precondition"}}`), "7", "3")
	f.Add(uint8(2), []byte(`denied`), "7", "3")
	f.Add(uint8(0), []byte(`{}`), "017", "3")
	f.Add(uint8(0), []byte(`{}`), "7", "x")
	f.Add(uint8(3), []byte(`{}`), "", "")
	f.Add(uint8(4), []byte(`{}`), "", "")
	f.Fuzz(func(t *testing.T, code uint8, body []byte, gen, size string) {
		status := []int{http.StatusOK, http.StatusPreconditionFailed, http.StatusForbidden, http.StatusNotFound, http.StatusNotModified}[code%5]
		store := func() *gcs.Store {
			h := http.Header{"X-Goog-Generation": {gen}, "X-Goog-Stored-Content-Length": {size}}
			return gcs.New(&http.Client{Transport: &replies{status: status, header: h, body: body}}, "http://gcs.invalid", "b")
		}
		numeric := func(v objectstore.Version) bool {
			return v != "" && strings.Trim(string(v), "0123456789") == ""
		}

		if o, err := store().Get(t.Context(), "k", ""); err == nil {
			_ = o.Body.Close()
			if status != http.StatusOK || !numeric(o.Version) {
				t.Fatalf("Get returned version %q for status %d", o.Version, status)
			}
		}

		v, err := store().Put(t.Context(), "k", strings.NewReader("x"), 1, objectstore.CreateOnly())
		switch {
		case err == nil:
			if status != http.StatusOK || !numeric(v) {
				t.Fatalf("Put returned version %q for status %d", v, status)
			}
		case errors.Is(err, objectstore.ErrPreconditionFailed) != (status == http.StatusPreconditionFailed),
			errors.Is(err, objectstore.ErrUnknownOutcome) == (status == http.StatusPreconditionFailed):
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
