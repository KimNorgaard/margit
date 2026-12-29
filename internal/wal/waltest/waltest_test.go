package waltest_test

import (
	"bytes"
	"errors"
	"runtime"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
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
	if rec, found, err := reviewindex.Lookup(t.Context(), s, reviewindex.Tree{RepoID: repoID, ManifestVersion: got.Manifest.GetSchemaVersion(), Review: r}, key); err != nil || !found || rec.Seq != 3 {
		t.Errorf("record of the ref = %v, %t, %v, want seq 3", rec, found, err)
	}
}

// Two fixtures made at the same time have different writer tokens. A ULID cut to
// 16 bytes begins with its 10-character timestamp, so such tokens share it.
func TestEnableReviewWriterToken(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const timestamp = 10
		var tokens [2][]byte
		for i, repoID := range []string{"01JF0000000000000000000000", "01JF0000000000000000000001"} {
			s := fake.New(time.Now)
			w := wal.NewWriter(s, wal.NewGuard(s, nil), signingtest.Signer(), time.Now)
			if _, err := w.Create(t.Context(), wal.Actor{}, repoID, "acme", "app", []byte("refs/heads/main")); err != nil {
				t.Fatal(err)
			}
			snap := waltest.EnableReview(t, s, signingtest.Signer(), repoID, "initial-01ARYZ6S41TSV4RRFFQ69G5FAV")
			tokens[i] = snap.Manifest.GetWriterToken()
			if len(tokens[i]) != 16 {
				t.Fatalf("writer token = %x, want 16 bytes", tokens[i])
			}
		}
		if bytes.Equal(tokens[0][:timestamp], tokens[1][:timestamp]) {
			t.Errorf("writer tokens %x and %x share their first %d bytes, want random ones", tokens[0], tokens[1], timestamp)
		}
	})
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

// A report keeps the index complete, with and without a ref policy.
func TestReportCheck(t *testing.T) {
	const (
		repoID, commit    = "01JF0000000000000000000000", "1111111111111111111111111111111111111111"
		subject, tokenID  = "serviceaccount:ci", "01ARYZ6S41TSV4RRFFQ69G5FA5"
		checkName, marker = "ci/build", "initial-01ARYZ6S41TSV4RRFFQ69G5FAV"
	)
	s := fake.New(time.Now)
	guard := wal.NewGuard(s, signingtest.Verifier(t, fake.New(time.Now)))
	w := wal.NewWriter(s, guard, signingtest.Signer(), time.Now)
	snap, err := w.Create(t.Context(), wal.Actor{}, repoID, "acme", "app", []byte("refs/heads/main"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Push(t.Context(), wal.Actor{}, repoID, snap, []*margitv1.RefUpdate{{Ref: []byte("refs/heads/main"), NewOid: commit}}, nil, nil); err != nil {
		t.Fatal(err)
	}
	waltest.EnableReview(t, s, signingtest.Signer(), repoID, marker)
	key, err := reviewindex.CheckResultKey(commit, checkName, subject)
	if err != nil {
		t.Fatal(err)
	}

	var after uint64
	for _, tc := range []struct {
		version uint32
		id      string
	}{
		{manifest.ReviewSchemaVersion, "01ARYZ6S41TSV4RRFFQ69G5FA6"},
		{manifest.RefPolicySchemaVersion, "01ARYZ6S41TSV4RRFFQ69G5FA7"},
	} {
		version := tc.version
		if version == manifest.RefPolicySchemaVersion {
			waltest.SetRefPolicy(t, s, signingtest.Signer(), repoID, &margitv1.RefPolicy{Revision: "01ARYZ6S41TSV4RRFFQ69G5FAV"})
		}
		result := &margitv1.ReviewCheckResult{
			Context: checkName, State: margitv1.CheckState_CHECK_STATE_SUCCESS, Id: tc.id,
			After: after, ReporterSubject: subject, TokenId: tokenID,
		}
		want := waltest.ReportCheck(t, s, signingtest.Signer(), repoID, &margitv1.Entry{
			Actor: subject, ActorTokenId: tokenID,
			Body: &margitv1.Entry_ReportCheck{ReportCheck: &margitv1.ReportCheck{Commit: commit, Result: result}},
		}).Manifest
		got, err := guard.Read(t.Context(), repoID)
		if err != nil {
			t.Fatalf("version %d: %v", version, err)
		}
		m := got.Manifest
		r := m.GetReview()
		if !proto.Equal(m, want) || m.GetSchemaVersion() != version || r.GetMarker() != marker || r.GetThroughSeq() != m.GetSeq() {
			t.Errorf("version %d: manifest = %v, want %v with a complete index", version, m, want)
		}
		rec, found, err := reviewindex.Lookup(t.Context(), s, reviewindex.Tree{RepoID: repoID, ManifestVersion: m.GetSchemaVersion(), Review: r}, key)
		if err != nil || !found || rec.Seq != m.GetSeq() {
			t.Fatalf("version %d: record = %v, %t, %v, want seq %d", version, rec, found, err, m.GetSeq())
		}
		if c, err := reviewindex.DecodeCheckResult(rec); err != nil || !proto.Equal(c, result) {
			t.Errorf("version %d: result = %v, %v, want %v", version, c, err, result)
		}
		after = m.GetSeq()
	}
}

// The index stays valid and complete around a value that no writer would store.
func TestAddReviewRecord(t *testing.T) {
	const repoID, id = "01JF0000000000000000000000", "01ARYZ6S41TSV4RRFFQ69G5FA5"
	s := fake.New(time.Now)
	guard := wal.NewGuard(s, signingtest.Verifier(t, fake.New(time.Now)))
	if _, err := wal.NewWriter(s, guard, signingtest.Signer(), time.Now).Create(t.Context(), wal.Actor{}, repoID, "acme", "app", []byte("refs/heads/main")); err != nil {
		t.Fatal(err)
	}
	waltest.EnableReview(t, s, signingtest.Signer(), repoID, "initial-01ARYZ6S41TSV4RRFFQ69G5FAV")
	key, err := reviewindex.WithdrawalKey(id, id, id)
	if err != nil {
		t.Fatal(err)
	}
	want := waltest.AddReviewRecord(t, s, signingtest.Signer(), repoID, reviewindex.Record{Key: key, UncheckedValue: []byte("garbage")}).Manifest
	got, err := guard.Read(t.Context(), repoID)
	if err != nil {
		t.Fatal(err)
	}
	m := got.Manifest
	r := m.GetReview()
	if !proto.Equal(m, want) || r.GetThroughSeq() != m.GetSeq() {
		t.Errorf("manifest = %v, want %v with a complete index", m, want)
	}
	rec, found, err := reviewindex.Lookup(t.Context(), s, reviewindex.Tree{RepoID: repoID, ManifestVersion: m.GetSchemaVersion(), Review: r}, key)
	if err != nil || !found || rec.Seq != m.GetSeq() || string(rec.UncheckedValue) != "garbage" {
		t.Errorf("record = %v, %t, %v, want garbage at seq %d", rec, found, err, m.GetSeq())
	}
}

// The new index replaces the old one whole, in a manifest that a guard accepts.
func TestSetReviewRoot(t *testing.T) {
	const repoID, id = "01JF0000000000000000000000", "01ARYZ6S41TSV4RRFFQ69G5FA5"
	s := fake.New(time.Now)
	guard := wal.NewGuard(s, signingtest.Verifier(t, fake.New(time.Now)))
	if _, err := wal.NewWriter(s, guard, signingtest.Signer(), time.Now).Create(t.Context(), wal.Actor{}, repoID, "acme", "app", []byte("refs/heads/main")); err != nil {
		t.Fatal(err)
	}
	empty := waltest.EnableReview(t, s, signingtest.Signer(), repoID, "initial-01ARYZ6S41TSV4RRFFQ69G5FAV").Manifest.GetReview().GetRoot()
	key, err := reviewindex.WithdrawalKey(id, id, id)
	if err != nil {
		t.Fatal(err)
	}
	snap := waltest.AddReviewRecord(t, s, signingtest.Signer(), repoID, reviewindex.Record{Key: key, UncheckedValue: []byte("x")})

	want := waltest.SetReviewRoot(t, s, signingtest.Signer(), repoID, snap, empty).Manifest
	got, err := guard.Read(t.Context(), repoID)
	if err != nil {
		t.Fatal(err)
	}
	m := got.Manifest
	r := m.GetReview()
	if !proto.Equal(m, want) || m.GetSeq() != snap.Manifest.GetSeq()+1 || r.GetThroughSeq() != m.GetSeq() || !proto.Equal(r.GetRoot(), empty) {
		t.Errorf("manifest = %v, want %v with a complete index at root %v", m, want, empty)
	}
	if _, found, err := reviewindex.Lookup(t.Context(), s, reviewindex.Tree{RepoID: repoID, ManifestVersion: m.GetSchemaVersion(), Review: r}, key); err != nil || found {
		t.Errorf("record of the old index found: %t, %v", found, err)
	}
}

// fatalTB records the arguments of Fatal instead of failing the test.
type fatalTB struct {
	testing.TB
	fatal []any
}

func (f *fatalTB) Fatal(args ...any) {
	f.fatal = args
	runtime.Goexit()
}

// A commit after the snapshot was read keeps its index.
func TestSetReviewRootStale(t *testing.T) {
	const repoID, id = "01JF0000000000000000000000", "01ARYZ6S41TSV4RRFFQ69G5FA5"
	s := fake.New(time.Now)
	guard := wal.NewGuard(s, signingtest.Verifier(t, fake.New(time.Now)))
	if _, err := wal.NewWriter(s, guard, signingtest.Signer(), time.Now).Create(t.Context(), wal.Actor{}, repoID, "acme", "app", []byte("refs/heads/main")); err != nil {
		t.Fatal(err)
	}
	stale := waltest.EnableReview(t, s, signingtest.Signer(), repoID, "initial-01ARYZ6S41TSV4RRFFQ69G5FAV")
	key, err := reviewindex.WithdrawalKey(id, id, id)
	if err != nil {
		t.Fatal(err)
	}
	want := waltest.AddReviewRecord(t, s, signingtest.Signer(), repoID, reviewindex.Record{Key: key, UncheckedValue: []byte("x")})

	tb, done := &fatalTB{TB: t}, make(chan struct{})
	go func() {
		defer close(done)
		waltest.SetReviewRoot(tb, s, signingtest.Signer(), repoID, stale, stale.Manifest.GetReview().GetRoot())
	}()
	<-done
	if len(tb.fatal) != 1 {
		t.Fatalf("Fatal got %v, want one error", tb.fatal)
	}
	if err, ok := tb.fatal[0].(error); !ok || !errors.Is(err, objectstore.ErrPreconditionFailed) {
		t.Errorf("Fatal got %v, want %v", tb.fatal[0], objectstore.ErrPreconditionFailed)
	}
	got, err := guard.Read(t.Context(), repoID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Version != want.Version || !proto.Equal(got.Manifest, want.Manifest) {
		t.Errorf("manifest = %v, want %v", got.Manifest, want.Manifest)
	}
}

// Only the index of a version 5 manifest can hold an automatic version.
func TestReviewManifest(t *testing.T) {
	const (
		repoID, marker        = "01JF0000000000000000000000", "initial-01ARYZ6S41TSV4RRFFQ69G5FAV"
		pull, previous, later = "01ARYZ6S41TSV4RRFFQ69G5FP1", "01ARYZ6S41TSV4RRFFQ69G5FV1", "01ARYZ6S41TSV4RRFFQ69G5FV2"
		oid                   = "1111111111111111111111111111111111111111"
	)
	rec, err := reviewindex.AutomaticVersionRecord(pull, later, 7, &margitv1.ReviewAutomaticVersion{
		ForgeClientId: "forge", PreviousVersionId: previous, SourceSeq: 6, SourceOid: oid, TargetOid: oid, MergeBase: oid,
	})
	if err != nil {
		t.Fatal(err)
	}
	for version, want := range map[uint32]error{4: reviewindex.ErrNode, 5: nil} {
		s := fake.New(time.Now)
		m := waltest.ReviewManifest(t, s, repoID, marker, version, 7, rec)
		if m.GetSeq() != 7 || m.GetReview().GetThroughSeq() != 7 || m.GetReview().GetMarker() != marker {
			t.Errorf("manifest = %v, want a complete index at seq 7", m)
		}
		got, found, err := reviewindex.LookupVersion(t.Context(), s, reviewindex.Tree{RepoID: repoID, ManifestVersion: m.GetSchemaVersion(), Review: m.GetReview()}, pull, later)
		if !errors.Is(err, want) || found != (want == nil) || found && !bytes.Equal(got.Key, rec.Key) {
			t.Errorf("version %d: LookupVersion = %v, %t, %v, want %v", version, got, found, err, want)
		}
	}
}

// The raised manifest is one that a guard accepts, and a later ref policy keeps its version.
func TestRaiseVersion(t *testing.T) {
	const repoID = "01JF0000000000000000000000"
	s := fake.New(time.Now)
	guard := wal.NewGuard(s, signingtest.Verifier(t, fake.New(time.Now)))
	if _, err := wal.NewWriter(s, guard, signingtest.Signer(), time.Now).Create(t.Context(), wal.Actor{}, repoID, "acme", "app", []byte("refs/heads/main")); err != nil {
		t.Fatal(err)
	}
	waltest.EnableReview(t, s, signingtest.Signer(), repoID, "initial-01ARYZ6S41TSV4RRFFQ69G5FAV")
	policy := &margitv1.RefPolicy{Revision: "01ARYZ6S41TSV4RRFFQ69G5FAV"}
	for i, commit := range []func() manifest.Snapshot{
		func() manifest.Snapshot { return waltest.RaiseVersion(t, s, signingtest.Signer(), repoID) },
		func() manifest.Snapshot { return waltest.SetRefPolicy(t, s, signingtest.Signer(), repoID, policy) },
	} {
		want := commit().Manifest
		got, err := guard.Read(t.Context(), repoID)
		if err != nil {
			t.Fatalf("commit %d: %v", i, err)
		}
		m := got.Manifest
		if !proto.Equal(m, want) || m.GetSchemaVersion() != manifest.AutomaticSchemaVersion || m.GetReview().GetThroughSeq() != m.GetSeq() {
			t.Errorf("commit %d: manifest = %v, want %v in version 5 with a complete index", i, m, want)
		}
	}
}
