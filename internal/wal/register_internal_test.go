package wal

import (
	"errors"
	"testing"
	"testing/synctest"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	pullRequestID  = "01ARYZ6S41TSV4RRFFQ69G5FP1"
	firstVersionID = "01ARYZ6S41TSV4RRFFQ69G5FV1"
	laterVersionID = "01ARYZ6S41TSV4RRFFQ69G5FV2"
	restoredMarker = "restored-01ARYZ6S41TSV4RRFFQ69G5FAV"
	otherMarker    = "initial-01ARYZ6S41TSV4RRFFQ69G5FAX"
	registerer     = "oidc-0123456789abcdef0123456789abcdef:alice"
)

func registeredVersion() *margitv1.ReviewVersion {
	return &margitv1.ReviewVersion{AuthorAccountId: alice, AuthorSubject: registerer, SourceOid: oldOID, TargetOid: oldOID, MergeBase: oldOID}
}

func registration() *margitv1.RegisterPullRequest {
	return &margitv1.RegisterPullRequest{
		PullRequestId: pullRequestID,
		PullRequest: &margitv1.ReviewPullRequest{
			OpenerAccountId: alice, OpenerSubject: registerer,
			SourceRef: refName(1), TargetRef: refName(2), FirstVersionId: firstVersionID,
		},
		FirstVersion: registeredVersion(),
	}
}

// Both registrations commit an entry and their records in one CAS, and move no
// ref. An ID that is taken stops the commit before it uploads anything.
func TestRegister(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, w, snap := indexedSnapshot(t)
		actor := Actor{Subject: registerer, AccountID: alice}
		first, err := w.RegisterPullRequest(t.Context(), actor, reviewRepo, snap, registration(), nil)
		if err != nil {
			t.Fatal(err)
		}
		checkStoredManifest(t, s, first)
		later := &margitv1.RegisterVersion{PullRequestId: pullRequestID, VersionId: laterVersionID, Version: registeredVersion()}
		second, err := w.RegisterVersion(t.Context(), actor, reviewRepo, first, later, nil)
		if err != nil {
			t.Fatal(err)
		}
		checkStoredManifest(t, s, second)

		m := second.Manifest
		if m.GetSeq() != 4 || m.GetReview().GetThroughSeq() != 4 || len(m.GetRefs()) != len(snap.Manifest.GetRefs()) {
			t.Errorf("seq %d, through_seq %d and %d refs, want 4, 4 and the same refs", m.GetSeq(), m.GetReview().GetThroughSeq(), len(m.GetRefs()))
		}
		for id, seq := range map[string]uint64{firstVersionID: 3, laterVersionID: 4} {
			key, err := reviewindex.VersionKey(pullRequestID, id)
			if err != nil {
				t.Fatal(err)
			}
			rec, found, err := reviewindex.Lookup(t.Context(), s, reviewRepo, m.GetReview().GetRoot(), 4, key)
			if err != nil || !found || rec.Seq != seq {
				t.Errorf("version %s: seq %d, %t, %v, want %d", id, rec.Seq, found, err, seq)
			}
		}

		key, err := reviewindex.PullRequestKey(pullRequestID)
		if err != nil {
			t.Fatal(err)
		}
		rec, found, err := reviewindex.Lookup(t.Context(), s, reviewRepo, m.GetReview().GetRoot(), 4, key)
		if err != nil || !found {
			t.Fatalf("pull request: %t, %v, want its record", found, err)
		}
		if p, err := reviewindex.DecodePullRequest(rec); err != nil || !proto.Equal(p, registration().GetPullRequest()) {
			t.Errorf("pull request = %v, %v, want %v", p, err, registration().GetPullRequest())
		}

		s.puts = map[string]int{}
		if _, err := w.RegisterPullRequest(t.Context(), actor, reviewRepo, second, registration(), nil); !errors.Is(err, reviewindex.ErrRegistered) {
			t.Errorf("same pull request: %v, want ErrRegistered", err)
		}
		if _, err := w.RegisterVersion(t.Context(), actor, reviewRepo, second, later, nil); !errors.Is(err, reviewindex.ErrRegistered) {
			t.Errorf("same version: %v, want ErrRegistered", err)
		}
		if _, err := w.RegisterVersion(t.Context(), actor, reviewRepo, first, &margitv1.RegisterVersion{PullRequestId: pullRequestID, VersionId: "01ARYZ6S41TSV4RRFFQ69G5FV3", Version: registeredVersion()}, nil); !errors.Is(err, ErrConflict) {
			t.Errorf("older snapshot: %v, want ErrConflict", err)
		}
	})
}

// A refused registration sends nothing. A push would commit without records
// after a gap or under a restored marker, but a registration must not.
func TestRegisterRefusedBeforeUpload(t *testing.T) {
	actor := Actor{Subject: registerer, AccountID: alice}
	for name, tc := range map[string]struct {
		marker string
		edit   func(snap *manifest.Snapshot)
		actor  Actor
		want   error
	}{
		"not enabled":     {podMarker, func(snap *manifest.Snapshot) { snap.Manifest.Review = nil }, actor, ErrReviewUnavailable},
		"gap":             {podMarker, func(snap *manifest.Snapshot) { snap.Manifest.Review.ThroughSeq = 1 }, actor, ErrReviewUnavailable},
		"restored marker": {restoredMarker, nil, actor, ErrReviewUnavailable},
		"other marker":    {otherMarker, nil, actor, ErrReviewUnavailable},
		"no marker":       {"", nil, actor, ErrReviewUnavailable},
		"invalid state":   {podMarker, func(snap *manifest.Snapshot) { snap.Manifest.Review.Root = nil }, actor, ErrReviewState},
		"damaged index":   {podMarker, func(snap *manifest.Snapshot) { snap.Manifest.Review.Root.Sha384 = make([]byte, 48) }, actor, reviewindex.ErrNode},
		"no version":      {podMarker, func(snap *manifest.Snapshot) { snap.Version = "" }, actor, objectstore.ErrInvalidCondition},
		"other account":   {podMarker, nil, Actor{Subject: registerer, AccountID: bob}, nil},
		"no account":      {podMarker, nil, Actor{Subject: registerer}, nil},
		"other subject":   {podMarker, nil, Actor{Subject: registerer + "2", AccountID: alice}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, w, snap := indexedSnapshot(t)
				if tc.edit != nil {
					tc.edit(&snap)
				}
				before := proto.CloneOf(snap.Manifest)
				_, err := w.WithReviewMarkers(podMarkers(tc.marker)).RegisterPullRequest(t.Context(), tc.actor, reviewRepo, snap, registration(), nil)
				if err == nil || tc.want != nil && !errors.Is(err, tc.want) || errors.Is(err, ErrConflict) || errors.Is(err, ErrUnknownOutcome) {
					t.Errorf("RegisterPullRequest = %v, want %v and a definite error", err, tc.want)
				}
				if len(s.puts) != 0 || !proto.Equal(snap.Manifest, before) {
					t.Errorf("sent %v, want nothing and an unchanged snapshot", s.puts)
				}
			})
		})
	}
}

func TestCheckReview(t *testing.T) {
	_, plain, snap := reviewSnapshot(t)
	for name, tc := range map[string]struct {
		pod, request string
		edit         func(m *margitv1.Manifest)
		want         error
	}{
		"available":              {pod: podMarker, request: podMarker},
		"other request marker":   {pod: podMarker, request: otherMarker, want: ErrReviewUnavailable},
		"no request marker":      {pod: podMarker, want: ErrReviewUnavailable},
		"restored pod marker":    {pod: restoredMarker, request: podMarker, want: ErrReviewUnavailable},
		"both restored":          {pod: restoredMarker, request: restoredMarker, want: ErrReviewUnavailable},
		"no pod marker":          {request: podMarker, want: ErrReviewUnavailable},
		"not enabled":            {pod: podMarker, request: podMarker, edit: func(m *margitv1.Manifest) { m.Review = nil }, want: ErrReviewUnavailable},
		"not enabled, no marker": {edit: func(m *margitv1.Manifest) { m.Review = nil }, want: ErrReviewUnavailable},
		"gap":                    {pod: podMarker, request: podMarker, edit: func(m *margitv1.Manifest) { m.Seq++ }, want: ErrReviewUnavailable},
		"invalid state":          {pod: podMarker, request: podMarker, edit: func(m *margitv1.Manifest) { m.Review.Root = nil }, want: ErrReviewState},
	} {
		m := withReview(t, snap.Manifest, 1)
		m.Review.ThroughSeq = m.GetSeq()
		if tc.edit != nil {
			tc.edit(m)
		}
		if err := plain.WithReviewMarkers(podMarkers(tc.pod)).CheckReview(reviewRepo, m, tc.request); !errors.Is(err, tc.want) {
			t.Errorf("%s: CheckReview = %v, want %v", name, err, tc.want)
		}
	}
}

// The commit uses the nodes that the caller's lookups read, even when there is no
// room to keep more, and nothing past the limit stays for the next attempt.
func TestRegisterReusesLookup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, w, snap := indexedSnapshot(t)
		gets := &countedGets{Getter: s, gets: map[string]int{}}
		w.guard.g = gets
		reads := w.ReviewReads()
		reads.size = maxReviewReads

		pullRequest, err := reviewindex.PullRequestKey(pullRequestID)
		if err != nil {
			t.Fatal(err)
		}
		version, err := reviewindex.VersionKey(pullRequestID, firstVersionID)
		if err != nil {
			t.Fatal(err)
		}
		for _, key := range [][]byte{pullRequest, version} {
			if _, found, err := reads.Lookup(t.Context(), reviewRepo, snap.Manifest, key); err != nil || found {
				t.Fatalf("Lookup = %t, %v, want no record", found, err)
			}
		}
		if len(reads.overflow) < 2 || reads.lookingUp {
			t.Errorf("%d nodes over the limit kept, looking up %t, want the root and a leaf", len(reads.overflow), reads.lookingUp)
		}

		got, err := w.RegisterPullRequest(t.Context(), Actor{Subject: registerer, AccountID: alice}, reviewRepo, snap, registration(), reads)
		if err != nil {
			t.Fatal(err)
		}
		for key, n := range gets.take() {
			if n != 1 {
				t.Errorf("read %s %d times, want once", key, n)
			}
		}
		if reads.overflow != nil {
			t.Errorf("%d nodes over the limit kept after the commit", len(reads.overflow))
		}
		if _, found, err := w.ReviewReads().Lookup(t.Context(), reviewRepo, got.Manifest, version); err != nil || !found {
			t.Errorf("Lookup of the new version = %t, %v", found, err)
		}
	})
}

// Lookups of any number of keys keep a bounded number of bytes. The first ones keep
// their nodes, so the commit still reads the paths of its own records once.
func TestRegisterLookupsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, w, snap := indexedSnapshot(t)

		// Enough leaves that their nodes don't fit.
		refs := make([]int, 40_000)
		for i := range refs {
			refs[i] = indexedRefs + i
		}
		records := refRecords(t, 3, refs...)
		snap = commitRecords(t, s, w, snap, records...)

		gets := &countedGets{Getter: s, gets: map[string]int{}}
		w.guard.g = gets
		reads := w.ReviewReads()
		reads.size = maxReviewReads
		lookup := func(key []byte, want bool) {
			t.Helper()
			if _, found, err := reads.Lookup(t.Context(), reviewRepo, snap.Manifest, key); err != nil || found != want {
				t.Fatalf("Lookup = %t, %v, want %t", found, err, want)
			}
		}
		pullRequest, err := reviewindex.PullRequestKey(pullRequestID)
		if err != nil {
			t.Fatal(err)
		}
		version, err := reviewindex.VersionKey(pullRequestID, firstVersionID)
		if err != nil {
			t.Fatal(err)
		}
		lookup(pullRequest, false)
		lookup(version, false)
		own := gets.take()

		for i := 0; i < len(records); i += 50 {
			lookup(records[i].Key, true)
			size := 0
			for _, b := range reads.overflow {
				size += len(b)
			}
			if size > maxRegisterOverflow || size != reads.overflowSize {
				t.Fatalf("lookup %d: %d bytes kept and %d counted, want at most %d", i, size, reads.overflowSize, maxRegisterOverflow)
			}
		}
		if others := gets.take(); len(others) <= len(reads.overflow) {
			t.Fatalf("read %d nodes and kept %d, want more than fit", len(others), len(reads.overflow))
		}

		if _, err := w.RegisterPullRequest(t.Context(), Actor{Subject: registerer, AccountID: alice}, reviewRepo, snap, registration(), reads); err != nil {
			t.Fatal(err)
		}
		for key := range gets.take() {
			if own[key] != 0 {
				t.Errorf("the commit read %s again", key)
			}
		}
		if reads.overflow != nil || reads.overflowSize != 0 {
			t.Errorf("%d nodes of %d bytes over the limit kept after the commit", len(reads.overflow), reads.overflowSize)
		}
	})
}
