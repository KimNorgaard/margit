package wal

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// raise returns the next manifest after m in version 5, with a ref policy if policy
// is set. No writer can raise a manifest, so the caller stores it.
func raise(t *testing.T, m *margitv1.Manifest, policy bool) *margitv1.Manifest {
	t.Helper()
	next, err := nextManifest(m)
	if err != nil {
		t.Fatal(err)
	}
	next.SchemaVersion, next.Review.ThroughSeq = manifest.AutomaticSchemaVersion, next.GetSeq()
	if policy {
		next.RefPolicy = &margitv1.RefPolicy{Revision: "01ARYZ6S41TSV4RRFFQ69G5FAV", Rules: []*margitv1.RefPolicyRule{{Ref: refName(9), RequiredApprovals: 1}}}
	}
	return next
}

// noneIntroduced is for a push without new commits.
func noneIntroduced(context.Context, *margitv1.Manifest, []*margitv1.RefUpdate) ([]IntroducedCommit, error) {
	return nil, nil
}

// Every entry that a writer can commit on a version 5 manifest keeps the version and any
// ref policy, and signs the review hash of version 5, which a new guard checks.
func TestCommitsKeepVersion5(t *testing.T) {
	alicia := Actor{Subject: registerer, AccountID: alice}
	fromReceipt := func(_ ReviewReceipt, err error) error { return err }
	steps := []struct {
		name   string
		commit func(ctx context.Context, w *Writer, snap manifest.Snapshot) error
	}{
		{"push", func(ctx context.Context, w *Writer, snap manifest.Snapshot) error {
			_, err := w.PushReview(ctx, alicia, reviewRepo, snap, []*margitv1.RefUpdate{moveRef(50)}, nil, nil, Review{Introduced: noneIntroduced})
			return err
		}},
		{"visibility", func(ctx context.Context, w *Writer, snap manifest.Snapshot) error {
			_, err := w.SetVisibility(ctx, alicia, reviewRepo, snap, margitv1.Visibility_VISIBILITY_PUBLIC)
			return err
		}},
		{"default branch", func(ctx context.Context, w *Writer, snap manifest.Snapshot) error {
			_, err := w.SetDefaultBranch(ctx, alicia, reviewRepo, snap, refName(3))
			return err
		}},
		{"pull request", func(ctx context.Context, w *Writer, snap manifest.Snapshot) error {
			r := registration()
			r.PullRequestId = otherPullRequestID
			_, err := w.RegisterPullRequest(ctx, alicia, reviewRepo, snap, r, nil)
			return err
		}},
		{"version", func(ctx context.Context, w *Writer, snap manifest.Snapshot) error {
			r := &margitv1.RegisterVersion{PullRequestId: pullRequestID, VersionId: laterVersionID, Version: registeredVersion()}
			_, err := w.RegisterVersion(ctx, alicia, reviewRepo, snap, r, nil)
			return err
		}},
		{"approval", func(ctx context.Context, w *Writer, snap manifest.Snapshot) error {
			return fromReceipt(approveWith(approval(approveID, 0))(ctx, w, reviewer, snap, podMarker))
		}},
		{"withdrawal", func(ctx context.Context, w *Writer, snap manifest.Snapshot) error {
			return fromReceipt(withdrawWith(withdrawal(withdrawID))(ctx, w, reviewer, snap, podMarker))
		}},
		{"cancellation", func(ctx context.Context, w *Writer, snap manifest.Snapshot) error {
			return fromReceipt(cancelMerge(ctx, w, snap, readyMerge(func(b *margitv1.MergeBinding) { b.OperationId = laterID })))
		}},
		{"merge", func(ctx context.Context, w *Writer, snap manifest.Snapshot) error {
			return fromReceipt(commitMerge(ctx, w, snap, readyMerge(nil)))
		}},
	}
	for _, policy := range []bool{false, true} {
		t.Run(fmt.Sprintf("policy %t", policy), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, w, snap := decisionSnapshot(t)
				snap = storeReview(t, s.Store, raise(t, snap.Manifest, policy))
				first := snap
				for _, step := range steps {
					if err := step.commit(t.Context(), w, snap); err != nil {
						t.Fatalf("%s: %v", step.name, err)
					}
					next := current(t, s)
					checkStoredVersion(t, s, next, manifest.AutomaticSchemaVersion)
					checkSigned(t, s, snap, next.Manifest)
					if m := next.Manifest; m.GetSeq() != snap.Manifest.GetSeq()+1 || m.GetReview().GetThroughSeq() != m.GetSeq() {
						t.Errorf("%s: review state %v at seq %d, want a complete index at the next seq", step.name, m.GetReview(), m.GetSeq())
					}
					if !proto.Equal(next.Manifest.GetRefPolicy(), first.Manifest.GetRefPolicy()) {
						t.Errorf("%s: ref policy %v, want %v", step.name, next.Manifest.GetRefPolicy(), first.Manifest.GetRefPolicy())
					}
					snap = next
				}

				// The first policy and a later one keep the version too.
				rules := []*margitv1.RefPolicyRule{{Ref: refName(9), RequiredApprovals: 2}}
				set, err := w.SetRefPolicy(t.Context(), alicia, reviewRepo, snap, snap.Manifest.GetRefPolicy().GetRevision(), rules)
				if err != nil {
					t.Fatal(err)
				}
				checkStoredVersion(t, s, set, manifest.AutomaticSchemaVersion)
				checkSigned(t, s, snap, set.Manifest)
				if m := set.Manifest; m.GetReview().GetThroughSeq() != m.GetSeq() || m.GetRefPolicy().GetRules()[0].GetRequiredApprovals() != 2 {
					t.Errorf("review state %v and ref policy %v at seq %d", m.GetReview(), m.GetRefPolicy(), m.GetSeq())
				}
				snap = set

				// Under a restored marker the commit leaves the index as it is.
				w = w.WithReviewMarkers(podMarkers("restored-01ARYZ6S41TSV4RRFFQ69G5FAV"))
				got, err := w.SetVisibility(t.Context(), alicia, reviewRepo, snap, margitv1.Visibility_VISIBILITY_PRIVATE)
				if err != nil {
					t.Fatal(err)
				}
				checkStoredVersion(t, s, got, manifest.AutomaticSchemaVersion)
				if !proto.Equal(got.Manifest.GetReview(), snap.Manifest.GetReview()) {
					t.Errorf("review state %v after a gap, want %v", got.Manifest.GetReview(), snap.Manifest.GetReview())
				}
			})
		})
	}
}

// registerAutomatic stores the commit after snap that registers the first automatic
// version of the pull request in records, the leaf of snap, for the move of its source
// to newOID at sourceSeq. It raises the manifest to version 5, as release N+1 does. No
// writer can sign the entry, so the test signs it.
func registerAutomatic(t *testing.T, s *fake.Store, snap manifest.Snapshot, sourceSeq uint64, records []reviewindex.Record) manifest.Snapshot {
	t.Helper()
	next := raise(t, snap.Manifest, false)
	v := &margitv1.ReviewAutomaticVersion{
		ForgeClientId: forgeClient, PreviousVersionId: firstVersionID, SourceSeq: sourceSeq, SourceOid: newOID, TargetOid: oldOID, MergeBase: oldOID,
	}
	version, err := reviewindex.AutomaticVersionRecord(pullRequestID, laterVersionID, next.GetSeq(), v)
	if err != nil {
		t.Fatal(err)
	}
	move, err := reviewindex.SourceMoveRecord(pullRequestID, next.GetSeq(), &margitv1.ReviewSourceMove{SourceSeq: sourceSeq})
	if err != nil {
		t.Fatal(err)
	}
	next.Review.Root = putLeaf(t, s, next.GetSchemaVersion(), slices.Concat(records, []reviewindex.Record{version, move})...).GetReview().GetRoot()
	return storeHead(t, s, next, &margitv1.Entry{
		Actor: forgePrefix + forgeClient, RequestId: laterID,
		Body: &margitv1.Entry_RegisterAutomaticVersion{RegisterAutomaticVersion: &margitv1.RegisterAutomaticVersion{
			PullRequestId: pullRequestID, VersionId: laterVersionID, Version: v,
		}},
	})
}

// A push that starts on version 3 or 4 loses its CAS to the first automatic version,
// which raises the manifest. Its retry accepts that head entry, keeps version 5 and the
// automatic version, and signs the hash of version 5.
func TestPushRetryAcrossVersion5(t *testing.T) {
	const sourceSeq = 6
	must := func(rec reviewindex.Record, err error) reviewindex.Record {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return rec
	}
	records := slices.Concat(refRecords(t, sourceSeq, 1), refRecords(t, 2, 2, 3), []reviewindex.Record{
		must(reviewindex.PullRequestRecord(pullRequestID, registration().GetPullRequest())),
		must(reviewindex.VersionRecord(pullRequestID, firstVersionID, 5, registeredVersion())),
	})
	slices.SortFunc(records, func(a, b reviewindex.Record) int { return bytes.Compare(a.Key, b.Key) })
	for _, version := range []uint32{manifest.ReviewSchemaVersion, manifest.RefPolicySchemaVersion} {
		t.Run(fmt.Sprintf("from version %d", version), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, _, _ := reviewSnapshot(t)
				m := putLeaf(t, s, version, records...)
				m.DefaultBranch = refName(2)
				m.Refs = []*margitv1.Ref{{Name: refName(1), Oid: newOID}, {Name: refName(2), Oid: oldOID}, {Name: refName(3), Oid: oldOID}}
				if version == manifest.RefPolicySchemaVersion {
					m.RefPolicy = raise(t, m, true).GetRefPolicy()
				}
				snap := storeReview(t, s, m)
				raised := registerAutomatic(t, s, snap, sourceSeq, records)
				checkStoredVersion(t, s, raised, manifest.AutomaticSchemaVersion)

				w := newPod(t, s)
				rechecked := 0
				recheck := func(_, newer *margitv1.Manifest) error {
					rechecked++
					if !proto.Equal(newer, raised.Manifest) {
						t.Errorf("recheck got %v, want %v", newer, raised.Manifest)
					}
					return nil
				}
				got, err := w.PushReview(t.Context(), Actor{AccountID: alice}, reviewRepo, snap, []*margitv1.RefUpdate{moveRef(3)}, nil, recheck, Review{Introduced: noneIntroduced})
				if err != nil {
					t.Fatal(err)
				}
				if rechecked != 1 {
					t.Errorf("%d retries, want 1", rechecked)
				}
				checkStoredVersion(t, s, got, manifest.AutomaticSchemaVersion)
				checkSigned(t, s, raised, got.Manifest)
				if got.Manifest.GetSeq() != raised.Manifest.GetSeq()+1 || !proto.Equal(got.Manifest.GetRefPolicy(), snap.Manifest.GetRefPolicy()) {
					t.Errorf("manifest = %v, want the commit after %v", got.Manifest, raised.Manifest)
				}

				tree := reviewTree(reviewRepo, got.Manifest)
				kept, found, err := reviewindex.LookupVersion(t.Context(), s, tree, pullRequestID, laterVersionID)
				if err != nil || !found || kept.Seq != raised.Manifest.GetSeq() {
					t.Errorf("LookupVersion = %v, %t, %v, want the automatic version at seq %d", kept, found, err, raised.Manifest.GetSeq())
				}
				key, err := reviewindex.SourceMoveKey(pullRequestID)
				if err != nil {
					t.Fatal(err)
				}
				move, found, err := reviewindex.Lookup(t.Context(), s, tree, key)
				if err != nil || !found || move.Seq != raised.Manifest.GetSeq() {
					t.Errorf("Lookup of the source move = %v, %t, %v, want it at seq %d", move, found, err, raised.Manifest.GetSeq())
				}
				writePreviousReview(t, s, got.Manifest, version)
			})
		})
	}
}

// writePreviousReview writes three buckets for TestPreviousReviewReader if
// previousReviewDir is set. They hold m, whose head entry is a push, in version 5, stored
// as version, and stored as version with a head entry that signs the hash of version.
func writePreviousReview(t *testing.T, s *fake.Store, m *margitv1.Manifest, version uint32) {
	t.Helper()
	dir := os.Getenv(previousReviewDir)
	if dir == "" {
		return
	}
	dir = filepath.Join(dir, fmt.Sprint(version))

	lower := proto.CloneOf(m)
	lower.SchemaVersion = version

	control := proto.CloneOf(lower)
	last := len(control.GetEntries()) - 1

	// Verifier publishes the signing keys to s, so each bucket has them.
	_, e, err := Read(t.Context(), s, signingtest.Verifier(t, s), reviewRepo, control.GetEntries()[last])
	if err != nil {
		t.Fatal(err)
	}
	if e.GetPush() == nil {
		t.Fatalf("head entry %v, want a push", e)
	}
	if e.ReviewSha384, err = ReviewHash(reviewRepo, control); err != nil {
		t.Fatal(err)
	}
	b, err := Encode(e, signingtest.Signer())
	if err != nil {
		t.Fatal(err)
	}
	if control.Entries[last], err = newPod(t, s).upload(t.Context(), entryPrefix(reviewRepo, e.GetSeq())+ulid.New(time.Now()), bytes.NewReader(b)); err != nil {
		t.Fatal(err)
	}

	for name, m := range map[string]*margitv1.Manifest{"version5": m, "copy": lower, "control": control} {
		b, err := manifest.Encode(reviewRepo, m)
		if err != nil {
			t.Fatal(err)
		}
		writeBucket(t, filepath.Join(dir, name), s, b)
	}
}

// writeBucket writes each object of s to the file under dir that its key names, with
// stored in place of the manifest.
func writeBucket(t *testing.T, dir string, s *fake.Store, stored []byte) {
	t.Helper()
	for entry, err := range s.List(t.Context(), "", "") {
		if err != nil {
			t.Fatal(err)
		}
		b := stored
		if entry.Key != manifest.Key(reviewRepo) {
			o, err := s.Get(t.Context(), entry.Key, "")
			if err != nil {
				t.Fatal(err)
			}
			b, err = io.ReadAll(o.Body)
			_ = o.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
		}
		path := filepath.Join(dir, filepath.FromSlash(entry.Key))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// A push on a stored version 5 manifest keeps the record of an automatic version.
func TestPushKeepsAutomaticRecord(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, _, _ := reviewSnapshot(t)
		w := newPod(t, f)
		rec := automaticRecord(t)
		m := putLeaf(t, f, manifest.AutomaticSchemaVersion, rec)
		m.DefaultBranch = refName(1)
		snap := storeReview(t, f, m)
		got, err := w.PushReview(t.Context(), Actor{AccountID: alice}, reviewRepo, snap, []*margitv1.RefUpdate{{Ref: refName(1), NewOid: newOID}}, nil, nil, Review{Introduced: noneIntroduced})
		if err != nil {
			t.Fatal(err)
		}
		checkStoredVersion(t, f, got, manifest.AutomaticSchemaVersion)
		kept, found, err := w.ReviewReads().LookupVersion(t.Context(), reviewRepo, got.Manifest, pullRequestID, laterVersionID)
		if err != nil || !found || kept.Seq != rec.Seq || string(kept.UncheckedValue) != string(rec.UncheckedValue) {
			t.Errorf("LookupVersion = %v, %t, %v, want %v", kept, found, err, rec)
		}
	})
}
