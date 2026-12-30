package wal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const (
	automaticReqID = "01ARYZ6S41TSV4RRFFQ69G5FR4"
	thirdVersionID = "01ARYZ6S41TSV4RRFFQ69G5FV3"
	automaticOID   = "3333333333333333333333333333333333333333"
)

func automaticVersion(versionID, previousID string, sourceSeq uint64) *margitv1.RegisterAutomaticVersion {
	return &margitv1.RegisterAutomaticVersion{
		PullRequestId: pullRequestID, VersionId: versionID,
		Version: &margitv1.ReviewAutomaticVersion{
			ForgeClientId: forgeClient, PreviousVersionId: previousID, SourceSeq: sourceSeq,
			SourceOid: newOID, TargetOid: oldOID, MergeBase: oldOID,
		},
	}
}

func registerAutomatic(ctx context.Context, w *Writer, snap manifest.Snapshot, r *margitv1.RegisterAutomaticVersion) (manifest.Snapshot, error) {
	return w.RegisterAutomaticVersion(ctx, forgeClient, automaticReqID, reviewRepo, snap, r, nil)
}

// pushAutomaticSource commits a push that moves the source branch to oid, a commit that
// carol introduces.
func pushAutomaticSource(t *testing.T, w *Writer, snap manifest.Snapshot, oid string) manifest.Snapshot {
	t.Helper()
	update := &margitv1.RefUpdate{Ref: refName(1), OldOid: tipOf(t, snap, 1), NewOid: oid}
	introduced := func(context.Context, *margitv1.Manifest, []*margitv1.RefUpdate) ([]IntroducedCommit, error) {
		return []IntroducedCommit{{OID: oid}}, nil
	}
	got, err := w.PushReview(t.Context(), Actor{AccountID: carol}, reviewRepo, snap, []*margitv1.RefUpdate{update}, nil, nil, Review{Introduced: introduced})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// tipOf returns the commit of one of the refs of indexedSnapshot in snap.
func tipOf(t *testing.T, snap manifest.Snapshot, n int) string {
	t.Helper()
	for _, r := range snap.Manifest.GetRefs() {
		if bytes.Equal(r.GetName(), refName(n)) {
			return r.GetOid()
		}
	}
	t.Fatalf("no ref %s", refName(n))
	return ""
}

// firstAutomatic registers an automatic version on sizedSnapshot, for tests of the
// manifest's size and the CAS only. That snapshot has no such pull request and no source
// move after a first version, so register.Registrar would refuse the request. The writer
// leaves those checks to its caller, and they don't change how many bytes it adds.
func firstAutomatic(ctx context.Context, w *Writer, snap manifest.Snapshot) (manifest.Snapshot, error) {
	return registerAutomatic(ctx, w, snap, automaticVersion(laterVersionID, firstVersionID, 2))
}

// checkAutomatic checks that got is stored in version 5 as the commit of r after snap
// that changes only the index, and that its entry names the forge and no person. r must
// have the tips of both branches and the last move of the source branch.
func checkAutomatic(t *testing.T, s objectstore.Getter, snap, got manifest.Snapshot, r *margitv1.RegisterAutomaticVersion) {
	t.Helper()
	checkStoredVersion(t, s, got, manifest.AutomaticSchemaVersion)
	checkSigned(t, s, snap, got.Manifest)
	m, seq := got.Manifest, snap.Manifest.GetSeq()+1

	want := proto.CloneOf(snap.Manifest)
	want.SchemaVersion, want.Seq, want.WriterToken = manifest.AutomaticSchemaVersion, seq, m.GetWriterToken()
	want.Entries = append(want.Entries, m.GetEntries()[len(m.GetEntries())-1])
	want.Review.ThroughSeq, want.Review.Root = seq, m.GetReview().GetRoot()
	if !proto.Equal(m, want) {
		t.Errorf("manifest = %v, want %v", m, want)
	}

	_, e, err := Read(t.Context(), s, signingtest.Verifier(t, fake.New(time.Now)), reviewRepo, m.GetEntries()[len(m.GetEntries())-1])
	if err != nil {
		t.Fatal(err)
	}
	wantEntry := &margitv1.Entry{
		Seq: seq, RepoId: reviewRepo, Time: e.GetTime(), Actor: "forge:" + forgeClient, RequestId: automaticReqID,
		StateSha384: e.GetStateSha384(), ReviewSha384: e.GetReviewSha384(), RefPolicySha384: e.GetRefPolicySha384(),
		Body: &margitv1.Entry_RegisterAutomaticVersion{RegisterAutomaticVersion: r},
	}
	if !proto.Equal(e, wantEntry) {
		t.Errorf("entry = %v, want %v", e, wantEntry)
	}

	v := r.GetVersion()
	if source, target := tipOf(t, got, 1), tipOf(t, got, 2); v.GetSourceOid() != source || v.GetTargetOid() != target {
		t.Errorf("version of %s and %s, want the tips %s and %s", v.GetSourceOid(), v.GetTargetOid(), source, target)
	}
	refKey, err := reviewindex.RefKey(refName(1))
	if rec, found := lookUp(t, s, got, refKey, err); !found || rec.Seq != v.GetSourceSeq() {
		t.Errorf("source branch moved at seq %d, %t, want %d", rec.Seq, found, v.GetSourceSeq())
	}

	tree := reviewTree(reviewRepo, m)
	rec, found, err := reviewindex.LookupVersion(t.Context(), s, tree, r.GetPullRequestId(), r.GetVersionId())
	if err != nil || !found || rec.Seq != seq {
		t.Fatalf("version at seq %d, %t, %v, want %d", rec.Seq, found, err, seq)
	}
	if v, err := reviewindex.DecodeAutomaticVersion(rec); err != nil || !proto.Equal(v, r.GetVersion()) {
		t.Errorf("version = %v, %v, want %v", v, err, r.GetVersion())
	}
	key, err := reviewindex.SourceMoveKey(r.GetPullRequestId())
	rec, found = lookUp(t, s, got, key, err)
	if v, err := reviewindex.DecodeSourceMove(rec); !found || err != nil || rec.Seq != seq || v.GetSourceSeq() != r.GetVersion().GetSourceSeq() {
		t.Errorf("source move = %v at seq %d, %t, %v, want %d at %d", v, rec.Seq, found, err, r.GetVersion().GetSourceSeq(), seq)
	}
}

// The first automatic version raises the manifest from version 3 or 4, and a later one
// keeps version 5. Both keep the ref policy, and each follows a push to the source branch.
func TestRegisterAutomaticVersion(t *testing.T) {
	for _, policy := range []bool{false, true} {
		t.Run(fmt.Sprintf("policy %t", policy), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, w, snap := decisionSnapshot(t)
				if policy {
					snap = setRequired(t, s, snap, "ci/build")
				}
				snap = pushAutomaticSource(t, w, snap, automaticOID)
				before := proto.CloneOf(snap.Manifest)
				r := automaticVersion(laterVersionID, firstVersionID, 5)
				r.Version.SourceOid = automaticOID
				first, err := registerAutomatic(t.Context(), w, snap, r)
				if err != nil {
					t.Fatal(err)
				}
				if !proto.Equal(snap.Manifest, before) {
					t.Error("the snapshot changed")
				}
				checkAutomatic(t, s, snap, first, r)

				// The source branch moves back to the commit of the first version.
				pushed := pushAutomaticSource(t, w, first, newOID)
				r = automaticVersion(thirdVersionID, laterVersionID, 7)
				second, err := registerAutomatic(t.Context(), w, pushed, r)
				if err != nil {
					t.Fatal(err)
				}
				checkAutomatic(t, s, pushed, second, r)

				// The index refuses the same version, even for a new move, and a move that
				// isn't later than the last one with an automatic version.
				last := pushAutomaticSource(t, w, second, automaticOID)
				s.puts = map[string]int{}
				for name, r := range map[string]*margitv1.RegisterAutomaticVersion{
					"same version": automaticVersion(thirdVersionID, laterVersionID, 9),
					"same move":    automaticVersion("01ARYZ6S41TSV4RRFFQ69G5FV4", thirdVersionID, 7),
					"earlier move": automaticVersion("01ARYZ6S41TSV4RRFFQ69G5FV4", thirdVersionID, 5),
				} {
					if _, err := registerAutomatic(t.Context(), w, last, r); !errors.Is(err, reviewindex.ErrRegistered) {
						t.Errorf("%s: %v, want ErrRegistered", name, err)
					}
				}
				if len(s.puts) != 0 {
					t.Errorf("sent %v, want nothing", s.puts)
				}
			})
		})
	}
}

// A refused automatic version sends nothing, and the error is definite and doesn't name
// the client.
func TestRegisterAutomaticVersionRefused(t *testing.T) {
	type call struct {
		client, request, pod string
		snap                 *manifest.Snapshot
		r                    *margitv1.RegisterAutomaticVersion
	}
	for name, tc := range map[string]struct {
		edit func(c *call)
		want error // nil for one without a sentinel
	}{
		"not enabled":     {func(c *call) { c.snap.Manifest.Review = nil }, ErrReviewUnavailable},
		"gap":             {func(c *call) { c.snap.Manifest.Review.ThroughSeq-- }, ErrReviewUnavailable},
		"restored marker": {func(c *call) { c.pod = restoredMarker }, ErrReviewUnavailable},
		"other marker":    {func(c *call) { c.pod = otherMarker }, ErrReviewUnavailable},
		"no marker":       {func(c *call) { c.pod = "" }, ErrReviewUnavailable},
		"invalid state":   {func(c *call) { c.snap.Manifest.Review.Root = nil }, ErrReviewState},
		"damaged index":   {func(c *call) { c.snap.Manifest.Review.Root.Sha384 = make([]byte, 48) }, reviewindex.ErrNode},
		"no version":      {func(c *call) { c.snap.Version = "" }, objectstore.ErrInvalidCondition},

		"other client":     {func(c *call) { c.client = otherClient }, nil},
		"no client":        {func(c *call) { c.client = "" }, nil},
		"no request ID":    {func(c *call) { c.request = "" }, nil},
		"bad request ID":   {func(c *call) { c.request = "request" }, nil},
		"no body":          {func(c *call) { c.r = nil }, reviewindex.ErrKey},
		"no pull request":  {func(c *call) { c.r.PullRequestId = "" }, reviewindex.ErrKey},
		"no value":         {func(c *call) { c.r.Version = nil }, reviewindex.ErrRecord},
		"follows itself":   {func(c *call) { c.r.Version.PreviousVersionId = laterVersionID }, reviewindex.ErrRecord},
		"move at creation": {func(c *call) { c.r.Version.SourceSeq = 1 }, reviewindex.ErrRecord},
		"move at commit":   {func(c *call) { c.r.Version.SourceSeq = decisionSeq }, reviewindex.ErrRecord},
		"no merge base":    {func(c *call) { c.r.Version.MergeBase = "" }, reviewindex.ErrRecord},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, w, snap := decisionSnapshot(t)
				c := call{forgeClient, automaticReqID, podMarker, &snap, automaticVersion(laterVersionID, firstVersionID, 3)}
				tc.edit(&c)
				before := proto.CloneOf(snap.Manifest)
				_, err := w.WithReviewMarkers(podMarkers(c.pod)).RegisterAutomaticVersion(t.Context(), c.client, c.request, reviewRepo, snap, c.r, nil)
				if err == nil || tc.want != nil && !errors.Is(err, tc.want) || errors.Is(err, ErrConflict) || errors.Is(err, ErrUnknownOutcome) {
					t.Fatalf("got %v, want the definite error %v", err, tc.want)
				}
				if strings.Contains(err.Error(), "client-") {
					t.Errorf("the error %q names the client", err)
				}
				if len(s.puts) != 0 || !proto.Equal(snap.Manifest, before) {
					t.Errorf("sent %v, want nothing and an unchanged snapshot", s.puts)
				}
			})
		})
	}
}

// checkAutomaticTooLarge checks that an automatic version on snap is refused for the
// size and sends nothing.
func checkAutomaticTooLarge(t *testing.T, s *casStore, w *Writer, snap manifest.Snapshot) {
	t.Helper()
	s.puts = map[string]int{}
	before := storedManifest(t, s)
	if _, err := firstAutomatic(t.Context(), w, snap); err != ErrManifestTooLarge { //nolint:errorlint // It is returned unwrapped.
		t.Errorf("got %v, want ErrManifestTooLarge", err)
	}
	if len(s.puts) != 0 || !bytes.Equal(storedManifest(t, s), before) {
		t.Errorf("sent %v, want nothing and an unchanged manifest", s.puts)
	}
}

// An automatic version may write a manifest of exactly the cap. One of a byte more is
// refused before any upload, and commits once there is room. This checks sizes only, see
// firstAutomatic.
func TestRegisterAutomaticVersionManifestSize(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fits := MaxManifestSize - growth(t, firstAutomatic)
		s, w, snap := sizedSnapshot(t, fits)
		got, err := firstAutomatic(t.Context(), w, snap)
		if err != nil {
			t.Fatal(err)
		}
		checkStoredVersion(t, s, got, manifest.AutomaticSchemaVersion)
		if n := len(storedManifest(t, s)); n != MaxManifestSize || s.n != 1 {
			t.Errorf("stored %d bytes with %d CAS requests, want %d with one", n, s.n, MaxManifestSize)
		}

		for _, size := range []int{fits + 1, MaxManifestSize, MaxManifestSize + 1000} {
			s, w, snap := sizedSnapshot(t, size)
			checkAutomaticTooLarge(t, s, w, snap)
			got, err := firstAutomatic(t.Context(), w, compaction(t, s))
			if err != nil {
				t.Fatal(err)
			}
			checkStoredVersion(t, s, got, manifest.AutomaticSchemaVersion)
		}
	})
}

// A lost CAS is one attempt and a conflict. The caller's next call is checked against the
// manifest that won. This checks the CAS and sizes only, see firstAutomatic.
func TestRegisterAutomaticVersionConflict(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fits := MaxManifestSize - growth(t, firstAutomatic)
		for name, win := range map[string]func(t *testing.T, s *casStore) manifest.Snapshot{
			"filled":    fill,
			"compacted": compaction,
			"registered": func(t *testing.T, s *casStore) manifest.Snapshot {
				t.Helper()
				got, err := firstAutomatic(t.Context(), newPod(t, s.slowStore), current(t, s))
				if err != nil {
					t.Fatal(err)
				}
				return got
			},
		} {
			s, w, snap := sizedSnapshot(t, fits)
			var newer manifest.Snapshot
			s.before = func(int) { newer = win(t, s) }
			if _, err := firstAutomatic(t.Context(), w, snap); !errors.Is(err, ErrConflict) || s.n != 1 {
				t.Fatalf("%s: got %v after %d CAS requests, want ErrConflict after one", name, err, s.n)
			}
			s.before = nil
			if got := current(t, s); got.Version != newer.Version {
				t.Errorf("%s: the manifest that won was replaced", name)
			}

			switch name {
			case "filled":
				checkAutomaticTooLarge(t, s, w, newer)
			case "compacted":
				got, err := firstAutomatic(t.Context(), w, newer)
				if err != nil {
					t.Fatal(err)
				}
				checkStoredVersion(t, s, got, manifest.AutomaticSchemaVersion)
			case "registered":
				// The index comes before the size, so this isn't refused as too large.
				s.puts = map[string]int{}
				if _, err := firstAutomatic(t.Context(), w, newer); !errors.Is(err, reviewindex.ErrRegistered) || len(s.puts) != 0 {
					t.Errorf("got %v after %v, want only ErrRegistered", err, s.puts)
				}
			}
		}
	})
}

// A lost reply is resolved by the read-back. If that fails, the outcome is unknown, and
// the version can be registered. Another call for it then commits nothing.
func TestRegisterAutomaticVersionLostReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := automaticVersion(laterVersionID, firstVersionID, 5)
		r.Version.SourceOid = automaticOID
		for _, down := range []bool{false, true} {
			f, w, snap := decisionSnapshot(t)
			snap = pushAutomaticSource(t, w, snap, automaticOID)
			s, gets := &casStore{slowStore: f}, &downGets{Getter: f}
			w.s, w.guard.g = s, gets
			s.before = func(int) { gets.down = down }
			s.Add(fake.Rule{Op: fake.OpPut, Key: manifest.Key(reviewRepo), Times: 1, Fault: fake.DropResponse()})
			got, err := registerAutomatic(t.Context(), w, snap, r)
			if s.n != 1 {
				t.Errorf("down %t: %d CAS requests, want one", down, s.n)
			}
			if down {
				if !errors.Is(err, ErrUnknownOutcome) || errors.Is(err, ErrConflict) {
					t.Fatalf("got %v, want ErrUnknownOutcome", err)
				}
				got = current(t, f)
			} else if err != nil {
				t.Fatal(err)
			}
			checkAutomatic(t, f, snap, got, r)

			if _, err := registerAutomatic(t.Context(), w, got, r); !errors.Is(err, reviewindex.ErrRegistered) || s.n != 1 {
				t.Errorf("down %t: again got %v after %d CAS requests, want ErrRegistered and no other request", down, err, s.n)
			}
		}
	})
}
