package smarthttp

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/metrics"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/wal"
)

type delayCancel struct {
	context.Context
	resume chan struct{}
}

// Don't let context.WithCancel bypass AfterFunc and register directly with the parent.
func (delayCancel) Value(any) any { return nil }

// Let the handler observe the request ending before cancellation reaches git.
func (c delayCancel) AfterFunc(f func()) func() bool {
	return context.AfterFunc(c.Context, func() { <-c.resume; f() })
}

type deadlineRecorder struct{ *httptest.ResponseRecorder }

func (deadlineRecorder) SetReadDeadline(time.Time) error { return nil }

func TestTransferCancelBeforeGit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const id = "01JF0000000000000000000000"
		s := fake.New(nil)
		guard := wal.NewGuard(s, signingtest.Verifier(t, fake.New(time.Now)))
		w := wal.NewWriter(s, guard, signingtest.Signer(), time.Now)
		snap, err := w.Create(t.Context(), wal.Actor{}, id, "org", "repo", []byte("refs/heads/main"))
		if err != nil {
			t.Fatal(err)
		}
		reg := metrics.NewRegistry()
		h := &handler{
			Config: Config{
				Guard: guard, Cache: cache.New(t.TempDir(), s, guard, cache.Options{}),
				SpoolDir: t.TempDir(), Log: slog.New(slog.DiscardHandler), ReadSlots: make(chan struct{}, 1),
				PushSeconds:  reg.Histogram("push", "Push.", metrics.DefBuckets, "result"),
				FetchSeconds: reg.Histogram("fetch", "Fetch.", metrics.DefBuckets, "request", "result"),
			},
			slots: make(chan struct{}, 1), turns: map[string]chan struct{}{},
		}
		// The fetch waits for a slot and the push waits for the exclusive lock.
		h.ReadSlots <- struct{}{}
		err = h.Cache.Read(t.Context(), id, snap, func(context.Context, string, manifest.Snapshot) error {
			for service, body := range map[string]string{uploadPack: "0014command=ls-refs\n0000", receivePack: "0000"} {
				ctx, cancel := context.WithCancel(t.Context())
				resume := make(chan struct{})
				req := httptest.NewRequestWithContext(delayCancel{ctx, resume}, http.MethodPost, "/", strings.NewReader(body))
				req.Header.Set("Content-Type", "application/x-git-"+service+"-request")
				out := deadlineRecorder{httptest.NewRecorder()}
				// Time advances only once the wait blocks.
				time.AfterFunc(time.Second, cancel)
				if service == uploadPack {
					h.uploadPack(out, req, func(manifest.Snapshot) error { return nil }, id)
				} else {
					h.receivePack(out, req, authn.Principal{}, "", "org", "repo", id)
				}
				close(resume)
				cancel()
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if got := h.FetchSeconds.Count("ls_refs", "canceled"); got != 1 {
			t.Errorf("fetch canceled=%d, error=%d", got, h.FetchSeconds.Count("ls_refs", "error"))
		}
		if got := h.PushSeconds.Count("canceled"); got != 1 {
			t.Errorf("push canceled=%d, error=%d", got, h.PushSeconds.Count("error"))
		}
	})
}

func TestPushResultAfterCancellation(t *testing.T) {
	request, cancel := context.WithCancel(t.Context())
	cancel()
	if got := pushResult(request, t.Context(), resultCommitted, true, context.Canceled); got != resultCommitted {
		t.Errorf("push result %q, want committed", got)
	}
}
