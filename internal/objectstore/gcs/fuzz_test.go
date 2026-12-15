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

// replies answers the first request with status and body and the rest with an
// empty page, so a page token in body can't make a list endless.
type replies struct {
	status int
	body   []byte
	sent   bool
}

func (r *replies) RoundTrip(*http.Request) (*http.Response, error) {
	status, body := r.status, r.body
	if r.sent {
		status, body = http.StatusOK, []byte(`{}`)
	}
	r.sent = true
	return &http.Response{StatusCode: status, Status: http.StatusText(status), Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(body))}, nil
}

// FuzzReplies feeds one reply to Put and List. A Put must return a numeric
// generation or one of the errors the WAL acts on, because it decides from
// them whether a push landed.
func FuzzReplies(f *testing.F) {
	f.Add(uint8(0), []byte(`{"generation":"12"}`))
	f.Add(uint8(0), []byte(`{"generation":"-1"}`))
	f.Add(uint8(0), []byte(`{"generation":"1","items":[{"name":"k/a","size":"3","generation":"1","updated":"2026-01-02T03:04:05Z"}],"prefixes":["k/b/"],"nextPageToken":"t"}`))
	f.Add(uint8(0), []byte(`{"items":[{"name":"k/a","size":"x"}]}`))
	f.Add(uint8(0), []byte(`{`))
	f.Add(uint8(1), []byte(`{"error":{"message":"precondition"}}`))
	f.Add(uint8(2), []byte(`denied`))
	f.Fuzz(func(t *testing.T, code uint8, body []byte) {
		status := []int{http.StatusOK, http.StatusPreconditionFailed, http.StatusForbidden}[code%3]
		store := func() *gcs.Store {
			return gcs.New(&http.Client{Transport: &replies{status: status, body: body}}, "http://gcs.invalid", "b")
		}

		v, err := store().Put(t.Context(), "k", strings.NewReader("x"), 1, objectstore.CreateOnly())
		switch {
		case err == nil:
			if status != http.StatusOK || v == "" || strings.Trim(string(v), "0123456789") != "" {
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
