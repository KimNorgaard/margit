package compact_test

import (
	"context"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/compact"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/wal/waltest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	initialMarker  = "initial-01ARYZ6S41TSV4RRFFQ69G5FAV"
	restoredMarker = "restored-01ARYZ6S41TSV4RRFFQ69G5FAW"
)

// restart replaces the writer with that of a pod that starts with marker.
func (e *env) restart(marker string) {
	e.t.Helper()
	guard := wal.NewGuard(e.s, signingtest.Verifier(e.t, fake.New(time.Now)))
	e.w = wal.NewWriter(e.s, guard, signingtest.Signer(), time.Now).WithReviewMarkers(map[string]string{repoID: marker})
}

// tag pushes a tag that introduces no commit.
func (e *env) tag(name string) {
	e.t.Helper()
	none := wal.Review{Introduced: func(context.Context, *margitv1.Manifest, []*margitv1.RefUpdate) ([]wal.IntroducedCommit, error) {
		return nil, nil
	}}
	if _, err := e.w.PushReview(e.t.Context(), wal.Actor{}, repoID, e.snap(), []*margitv1.RefUpdate{{Ref: []byte("refs/tags/" + name), NewOid: e.head}}, nil, nil, none); err != nil {
		e.t.Fatal(err)
	}
}

// accepted returns the manifest as a pod that starts now accepts it. It must
// have the given schema version and, with review state, an intact index.
func (e *env) accepted(version uint32) *margitv1.Manifest {
	e.t.Helper()
	snap, err := wal.NewGuard(e.s, signingtest.Verifier(e.t, fake.New(time.Now))).Read(e.t.Context(), repoID)
	if err != nil {
		e.t.Fatal(err)
	}
	m := snap.Manifest
	if m.GetSchemaVersion() != version {
		e.t.Fatalf("manifest has version %d, want %d", m.GetSchemaVersion(), version)
	}
	if m.GetReview() == nil {
		return m
	}
	if err := reviewindex.Walk(e.t.Context(), e.s, repoID, m.GetReview().GetRoot(), m.GetReview().GetThroughSeq(), func(string) error { return nil }); err != nil {
		e.t.Fatal(err)
	}
	return m
}

// TestCompactKeepsReview checks that a compaction that folds the signed head
// entry and repacks keeps the version, the review state and the ref policy of the
// manifest it replaces, and that the next push still advances the index.
func TestCompactKeepsReview(t *testing.T) {
	for name, setup := range map[string]func(e *env){
		"no fault": func(*env) {},
		"lost reply": func(e *env) {
			e.s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/manifest", Times: 1, Fault: fake.FailAfter(objectstore.ErrUnknownOutcome)})
		},
		"push wins first": func(e *env) {
			e.h.before = func(key string) {
				if key == manifest.Key(repoID) {
					e.h.before = nil
					e.tag("raced")
				}
			}
		},
	} {
		for stored, tc := range map[string]struct {
			review, policy bool
			version        uint32
		}{
			"version 3":                 {review: true, version: 3},
			"version 4":                 {policy: true, version: 4},
			"version 4, review enabled": {review: true, policy: true, version: 4},
		} {
			t.Run(name+"/"+stored, func(t *testing.T) {
				e := newEnv(t)
				for range compact.RepackAt {
					e.push()
				}
				if tc.review {
					waltest.EnableReview(t, e.s, signingtest.Signer(), repoID, initialMarker)
				}
				if tc.policy {
					waltest.SetRefPolicy(t, e.s, signingtest.Signer(), repoID, &margitv1.RefPolicy{
						Revision: "01ARYZ6S41TSV4RRFFQ69G5FAV", Rules: []*margitv1.RefPolicyRule{{Ref: []byte("refs/heads/main"), RequiredApprovals: 1}},
					})
				}
				e.restart(initialMarker)
				e.tag("before")
				before := e.snap().Manifest
				foldTo := before.GetSeq()
				setup(e)
				raced := e.h.before != nil

				got, err := e.compactor().Compact(t.Context(), repoID, foldTo, true)
				if err != nil {
					t.Fatal(err)
				}
				m := e.accepted(tc.version)
				if !proto.Equal(m, got.Manifest) {
					t.Errorf("stored %v, want the returned %v", m, got.Manifest)
				}
				want := foldTo
				if raced {
					want++
				}
				check := func(m *margitv1.Manifest, seq uint64) {
					t.Helper()
					r := m.GetReview()
					if m.GetSeq() != seq || (r != nil) != tc.review || tc.review && (r.GetThroughSeq() != seq || r.GetMarker() != initialMarker) {
						t.Errorf("review state %v at seq %d, want a complete index at %d: %t", r, m.GetSeq(), seq, tc.review)
					}
					if !proto.Equal(m.GetRefPolicy(), before.GetRefPolicy()) {
						t.Errorf("ref policy %v, want %v", m.GetRefPolicy(), before.GetRefPolicy())
					}
				}
				check(m, want)
				if m.GetCheckpoint() == nil || len(m.GetEntries()) != int(want-foldTo) || len(m.GetPacks()) >= compact.RepackAt { // #nosec G115 -- At most 1.
					t.Errorf("checkpoint %v, %d entries and %d packs, want a fold and a repack", m.GetCheckpoint(), len(m.GetEntries()), len(m.GetPacks()))
				}

				e.restart(initialMarker)
				e.tag("after")
				check(e.accepted(tc.version), want+1)
			})
		}
	}
}

// TestReviewGapStays checks that the first commit after a restore leaves a gap
// that no restart, compaction or later commit closes, even if the commit loses
// the reply to its CAS and the operator puts the old marker back.
func TestReviewGapStays(t *testing.T) {
	e := newEnv(t)
	e.push()
	before := waltest.EnableReview(t, e.s, signingtest.Signer(), repoID, initialMarker).Manifest
	check := func(step string, seq uint64) {
		t.Helper()
		if m := e.accepted(manifest.ReviewSchemaVersion); m.GetSeq() != seq || !proto.Equal(m.GetReview(), before.GetReview()) {
			t.Fatalf("%s: review state %v at seq %d, want %v at %d", step, m.GetReview(), m.GetSeq(), before.GetReview(), seq)
		}
	}
	setVisibility := func(v margitv1.Visibility) {
		t.Helper()
		if _, err := e.w.SetVisibility(t.Context(), wal.Actor{}, repoID, e.snap(), v); err != nil {
			t.Fatal(err)
		}
	}

	e.restart(restoredMarker)
	e.s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/manifest", Times: 1, Fault: fake.FailAfter(objectstore.ErrUnknownOutcome)})
	setVisibility(margitv1.Visibility_VISIBILITY_PUBLIC)
	check("settings change with a lost reply", before.GetSeq()+1)

	e.restart(initialMarker)
	if _, err := e.compactor().Compact(t.Context(), repoID, before.GetSeq()+1, false); err != nil {
		t.Fatal(err)
	}
	if n := len(e.snap().Manifest.GetEntries()); n != 0 {
		t.Fatalf("%d entries left, want none", n)
	}
	check("compaction", before.GetSeq()+1)

	setVisibility(margitv1.Visibility_VISIBILITY_PRIVATE)
	check("settings change under the old marker", before.GetSeq()+2)
	e.tag("late")
	check("push under the old marker", before.GetSeq()+3)
}
