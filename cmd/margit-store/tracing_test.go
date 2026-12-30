package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/metrics"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/tracing"
	"github.com/KimNorgaard/margit/internal/tracingtest"
)

// The repository client records a span without a metrics listener. The
// account directory uses the same bucket through an unobserved client.
func TestTraceStoreRequests(t *testing.T) {
	isolate(t)
	rec, next := tracingtest.Collector(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			w.Header().Set("ETag", `"v"`)
			return
		}
		// Fail the GCS token request locally, before any request to Google.
		http.Error(w, "private-error", http.StatusBadRequest)
	}))
	defer srv.Close()
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", serviceAccount(t, srv.URL))
	for _, cfg := range []storeConfig{
		{store: storeS3, bucket: "private-bucket", s3Endpoint: srv.URL, s3PathStyle: true},
		{store: storeGCS, bucket: "private-bucket"},
	} {
		h := metrics.NewRegistry().Histogram("test_seconds", "Test.", metrics.DefBuckets, "method", "code")
		repos, err := newStore(t.Context(), cfg, h)
		if err != nil {
			t.Fatal(err)
		}
		directory, err := newServingStore(t.Context(), cfg, "ARCHIVE")
		if err != nil {
			t.Fatal(err)
		}
		for want, st := range []objectstore.Putter{directory, repos} {
			tr := rec.Start("push")
			_, err := st.Put(tracing.WithTrace(t.Context(), tr), "private-key", strings.NewReader("v"), 1, objectstore.CreateOnly())
			if cfg.store == storeGCS {
				if !errors.Is(err, objectstore.ErrUnknownOutcome) {
					t.Fatal("expected a GCS transport failure")
				}
				tr.End("error", true)
			} else {
				if err != nil {
					t.Fatal(err)
				}
				tr.End("committed", false)
			}
			b := string(next())
			if got := strings.Count(b, "store.request"); got != want {
				t.Errorf("%s: got %d store requests, want %d", cfg.store, got, want)
			}
			if strings.Contains(b, "private-") || strings.Contains(b, srv.URL) {
				t.Error("trace contains request data or error text")
			}
		}
	}
}
