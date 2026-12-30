package storageapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/wal"
)

func FuzzGiteaStatusReport(f *testing.F) {
	for _, body := range []string{
		`{"state":"warning","context":"ci"}`,
		`{"context":"ci","state":"success","description":"ok","target_url":"https://ci.invalid"}`,
		`{"state":"error","context":"ci","target_url":null}`, `{"state":"success","state":"pending"}`,
		`{"context":"ci","state":"skipped"}`, "null", "[]", "{}",
	} {
		f.Add([]byte(body))
	}
	h := new(handler)
	f.Fuzz(func(t *testing.T, b []byte) {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", bytes.NewReader(b))
		r.Header.Set("Content-Type", "application/json")
		w := bodyRecorder{httptest.NewRecorder()}
		row := h.readStatus(w, r)
		if row == nil {
			if w.Code != 400 && w.Code != 413 && w.Code != 422 {
				t.Fatalf("status %d", w.Code)
			}
			return
		}
		// Read accepted inputs independently to catch missing fields, nulls
		// and values assigned to the wrong field.
		var fields map[string]*string
		if err := json.Unmarshal(b, &fields); err != nil {
			t.Fatal(err)
		}
		want := map[string]string{"context": row.GetContext(), "state": row.GetState(), "description": row.GetDescription(), "target_url": row.GetTargetUrl()}
		if fields["context"] == nil || fields["state"] == nil {
			t.Fatalf("missing required fields in %q", b)
		}
		for name, value := range fields {
			if got, known := want[name]; !known || value == nil || *value != got {
				t.Fatalf("%q decoded as %v", b, row)
			}
		}
	})
}

func TestGiteaStatusDeadline(t *testing.T) {
	const repoID = "01JF0000000000000000000001"
	s := fake.New(nil)
	g := wal.NewGuard(s, signingtest.Verifier(t, fake.New(time.Now)))
	writer := wal.NewWriter(s, g, signingtest.Signer(), time.Now)
	snap, err := writer.Create(t.Context(), wal.Actor{}, repoID, "acme", "app", []byte("refs/heads/main"))
	if err != nil {
		t.Fatal(err)
	}
	h := &handler{Config: Config{Log: slog.New(slog.DiscardHandler)}}
	h.decider.Cache = cache.New(t.TempDir(), s, g, cache.Options{})
	for failure, want := range map[error]int{context.DeadlineExceeded: 503, errors.New("private"): 500} {
		w := httptest.NewRecorder()
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil)
		var deadline time.Time
		h.decider.Slot = func(ctx context.Context, _ func() error) error {
			deadline, _ = ctx.Deadline()
			return failure
		}
		before := time.Now()
		if h.statusCommit(w, r, &call{repoID: repoID, snap: snap}, strings.Repeat("a", 40)) || w.Code != want {
			t.Fatalf("commit lookup failure %v: got %d, want %d", failure, w.Code, want)
		}
		if deadline.Before(before.Add(time.Minute)) || deadline.After(time.Now().Add(time.Minute)) {
			t.Errorf("Git slot deadline %v, want 60s from start of lookup", deadline)
		}
	}
}
