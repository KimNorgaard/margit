package wal

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/tracing"
	"github.com/KimNorgaard/margit/internal/tracingtest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// Each fake operation stands in for one HTTP request.
type tracedStore struct{ *fake.Store }

func (s tracedStore) Put(ctx context.Context, key string, b io.ReadSeeker, size int64, c objectstore.Condition) (objectstore.Version, error) {
	defer tracing.FromContext(ctx).Step("store.request").End()
	return s.Store.Put(ctx, key, b, size, c)
}

func (s tracedStore) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	defer tracing.FromContext(ctx).Step("store.request").End()
	return s.Store.Get(ctx, key, v)
}

func TestTraceReviewUploads(t *testing.T) {
	rec, receive := tracingtest.Collector(t)
	f, _, snap := reviewSnapshot(t)
	s := tracedStore{f}
	w := NewWriter(s, NewGuard(s, signingtest.Verifier(t, fake.New(time.Now))), signingtest.Signer(), time.Now)
	_, _, nodes := newReviewUpload()
	s.Add(fake.Rule{Op: fake.OpPut, Key: manifest.Key(reviewRepo), Times: 1, Fault: fake.DropResponse()})
	e := &margitv1.Entry{Body: &margitv1.Entry_Push{Push: &margitv1.Push{}}}
	next := withReview(t, snap.Manifest, 1)
	key := newEntryKey(reviewRepo, next.GetSeq(), time.Now())
	tr := rec.Start("push")
	got, _, err := w.attempt(tracing.WithTrace(t.Context(), tr), Actor{}, reviewRepo, snap, next, time.Now(), e, key, nodes, nil, true)
	if err != nil || got.Manifest.GetSeq() != next.GetSeq() {
		t.Fatalf("commit after lost reply: %v, seq %d", err, got.Manifest.GetSeq())
	}
	tr.End("committed", false)
	// The first 48 of 100 nodes, then the entry, CAS, manifest read-back and
	// the signed entry the guard reads to verify it.
	b := string(receive())
	if n := strings.Count(b, "store.request"); n != 48+4 || rec.Drops().SpanLimit != 52 {
		t.Errorf("%d store requests, drops %+v", n, rec.Drops())
	}
	if strings.Count(b, "wal.publish") != 1 || strings.Count(b, "manifest.cas") != 1 {
		t.Error("lost the publication or CAS")
	}
}
