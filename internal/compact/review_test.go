package compact_test

import (
	"bytes"
	"context"
	"fmt"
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
	if err := reviewindex.Walk(e.t.Context(), e.s, reviewindex.Tree{RepoID: repoID, ManifestVersion: version, Review: m.GetReview()}, func(string) error { return nil }); err != nil {
		e.t.Fatal(err)
	}
	return m
}

// TestCompactKeepsReview checks that a compaction that folds the signed head
// entry and repacks keeps the version, the review state and the ref policy of the
// manifest it replaces. The next push advances a complete index and leaves one with
// a gap as it is.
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
			review, policy, gap bool
			version             uint32
		}{
			"version 3":                 {review: true, version: 3},
			"version 4":                 {policy: true, version: 4},
			"version 4, review enabled": {review: true, policy: true, version: 4},
			"version 3, gap":            {review: true, gap: true, version: 3},
			"version 4, gap":            {review: true, policy: true, gap: true, version: 4},
			"version 5":                 {review: true, version: 5},
			"version 5, ref policy":     {review: true, policy: true, version: 5},
			"version 5, gap":            {review: true, policy: true, gap: true, version: 5},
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
				if tc.version == manifest.AutomaticSchemaVersion {
					waltest.RaiseVersion(t, e.s, signingtest.Signer(), repoID)
				}
				if tc.gap {
					e.restart(restoredMarker)
					e.tag("gap")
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
					if m.GetSeq() != seq || (r != nil) != tc.review || tc.review && (r.GetThroughSeq() == seq) == tc.gap || tc.review && r.GetMarker() != initialMarker {
						t.Errorf("review state %v at seq %d, want seq %d with review: %t and a gap: %t", r, m.GetSeq(), seq, tc.review, tc.gap)
					}
					if tc.gap && !proto.Equal(r, before.GetReview()) {
						t.Errorf("review state %v after a gap, want %v", r, before.GetReview())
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
// the reply to its CAS and the operator puts the old marker back. The pushes
// don't say which commits they introduce, so one that used the index would fail.
func TestReviewGapStays(t *testing.T) {
	writes := []struct {
		name   string
		commit func(e *env) error
	}{
		{"push", func(e *env) error { e.push(); return nil }},
		{"default branch", func(e *env) error {
			snap, branch := e.snap(), []byte("refs/heads/other")
			if bytes.Equal(snap.Manifest.GetDefaultBranch(), branch) {
				branch = []byte("refs/heads/main")
			}
			_, err := e.w.SetDefaultBranch(e.t.Context(), wal.Actor{}, repoID, snap, branch)
			return err
		}},
		{"visibility", func(e *env) error {
			snap, v := e.snap(), margitv1.Visibility_VISIBILITY_PUBLIC
			if snap.Manifest.GetVisibility() == v {
				v = margitv1.Visibility_VISIBILITY_PRIVATE
			}
			_, err := e.w.SetVisibility(e.t.Context(), wal.Actor{}, repoID, snap, v)
			return err
		}},
	}
	for _, first := range writes {
		for _, version := range []uint32{manifest.ReviewSchemaVersion, manifest.RefPolicySchemaVersion} {
			t.Run(fmt.Sprintf("%s/version %d", first.name, version), func(t *testing.T) {
				e := newEnv(t)
				e.push()
				e.write([]*margitv1.RefUpdate{{Ref: []byte("refs/heads/other"), NewOid: e.head}}, nil)
				before := waltest.EnableReview(t, e.s, signingtest.Signer(), repoID, initialMarker).Manifest
				if version == manifest.RefPolicySchemaVersion {
					before = waltest.SetRefPolicy(t, e.s, signingtest.Signer(), repoID, &margitv1.RefPolicy{
						Revision: "01ARYZ6S41TSV4RRFFQ69G5FAV", Rules: []*margitv1.RefPolicyRule{{Ref: []byte("refs/heads/main")}},
					}).Manifest
				}
				seq := before.GetSeq()
				check := func(step string) {
					t.Helper()
					m := e.accepted(version)
					if m.GetSeq() != seq || !proto.Equal(m.GetReview(), before.GetReview()) {
						t.Fatalf("%s: review state %v at seq %d, want %v at %d", step, m.GetReview(), m.GetSeq(), before.GetReview(), seq)
					}
					if !proto.Equal(m.GetRefPolicy(), before.GetRefPolicy()) {
						t.Fatalf("%s: ref policy %v, want %v", step, m.GetRefPolicy(), before.GetRefPolicy())
					}
				}
				fold := func(step string) {
					t.Helper()
					if _, err := e.compactor().Compact(t.Context(), repoID, seq, false); err != nil {
						t.Fatalf("%s: %v", step, err)
					}
					if n := len(e.snap().Manifest.GetEntries()); n != 0 {
						t.Fatalf("%s: %d entries left, want none", step, n)
					}
					check(step)
				}

				e.restart(restoredMarker)
				e.s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/manifest", Times: 1, Fault: fake.FailAfter(objectstore.ErrUnknownOutcome)})
				if err := first.commit(e); err != nil {
					t.Fatal(err)
				}
				seq++
				check("first commit with a lost reply")

				e.restart(initialMarker)
				fold("compaction")

				for _, later := range writes {
					if err := later.commit(e); err != nil {
						t.Fatalf("%s under the old marker: %v", later.name, err)
					}
					seq++
					check(later.name + " under the old marker")
				}
				fold("compaction of the later commits")
			})
		}
	}
}
