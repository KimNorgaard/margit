package waltest_test

import (
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

func TestEnableReview(t *testing.T) {
	const repoID, marker = "01JF0000000000000000000000", "initial-01ARYZ6S41TSV4RRFFQ69G5FAV"
	s := fake.New(time.Now)
	guard := wal.NewGuard(s, signingtest.Verifier(t, fake.New(time.Now)))
	w := wal.NewWriter(s, guard, signingtest.Signer(), time.Now)
	snap, err := w.Create(t.Context(), wal.Actor{}, repoID, "acme", "app", []byte("refs/heads/main"))
	if err != nil {
		t.Fatal(err)
	}
	ref := []byte("refs/heads/main")
	if _, err := w.Push(t.Context(), wal.Actor{}, repoID, snap, []*margitv1.RefUpdate{{Ref: ref, NewOid: "1111111111111111111111111111111111111111"}}, nil, nil); err != nil {
		t.Fatal(err)
	}

	want := waltest.EnableReview(t, s, signingtest.Signer(), repoID, marker)
	got, err := guard.Read(t.Context(), repoID)
	if err != nil {
		t.Fatal(err)
	}
	r := got.Manifest.GetReview()
	if !proto.Equal(got.Manifest, want.Manifest) || got.Manifest.GetSchemaVersion() != manifest.ReviewSchemaVersion || r.GetMarker() != marker || r.GetThroughSeq() != 3 {
		t.Errorf("manifest = %v, want %v with a complete index at seq 3", got.Manifest, want.Manifest)
	}
	key, err := reviewindex.RefKey(ref)
	if err != nil {
		t.Fatal(err)
	}
	if rec, found, err := reviewindex.Lookup(t.Context(), s, repoID, r.GetRoot(), 3, key); err != nil || !found || rec.Seq != 3 {
		t.Errorf("record of the ref = %v, %t, %v, want seq 3", rec, found, err)
	}
}

// A policy can come before and after review, and needs no review state.
func TestSetRefPolicy(t *testing.T) {
	const repoID, marker = "01JF0000000000000000000000", "initial-01ARYZ6S41TSV4RRFFQ69G5FAV"
	s := fake.New(time.Now)
	guard := wal.NewGuard(s, signingtest.Verifier(t, fake.New(time.Now)))
	if _, err := wal.NewWriter(s, guard, signingtest.Signer(), time.Now).Create(t.Context(), wal.Actor{}, repoID, "acme", "app", []byte("refs/heads/main")); err != nil {
		t.Fatal(err)
	}
	first := &margitv1.RefPolicy{Revision: "01ARYZ6S41TSV4RRFFQ69G5FAV", Rules: []*margitv1.RefPolicyRule{{Ref: []byte("refs/heads/main")}}}
	second := &margitv1.RefPolicy{Revision: "01ARYZ6S41TSV4RRFFQ69G5FAW"}
	for i, tc := range []struct {
		commit func() manifest.Snapshot
		policy *margitv1.RefPolicy
		review bool
	}{
		{func() manifest.Snapshot { return waltest.SetRefPolicy(t, s, signingtest.Signer(), repoID, first) }, first, false},
		{func() manifest.Snapshot { return waltest.EnableReview(t, s, signingtest.Signer(), repoID, marker) }, first, true},
		{func() manifest.Snapshot { return waltest.SetRefPolicy(t, s, signingtest.Signer(), repoID, second) }, second, true},
	} {
		want := tc.commit().Manifest
		got, err := guard.Read(t.Context(), repoID)
		if err != nil {
			t.Fatalf("commit %d: %v", i, err)
		}
		m := got.Manifest
		if !proto.Equal(m, want) || m.GetSchemaVersion() != manifest.RefPolicySchemaVersion || !proto.Equal(m.GetRefPolicy(), tc.policy) {
			t.Errorf("commit %d: manifest = %v, want %v in version 4 with policy %v", i, m, want, tc.policy)
		}
		if (m.GetReview() != nil) != tc.review || tc.review && m.GetReview().GetThroughSeq() != m.GetSeq() {
			t.Errorf("commit %d: review state %v at seq %d, want a complete index: %t", i, m.GetReview(), m.GetSeq(), tc.review)
		}
	}
}
