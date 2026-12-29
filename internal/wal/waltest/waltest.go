// Package waltest provides repository states for tests, without the checks of the
// commands that commit them.
package waltest

import (
	"bytes"
	"crypto/rand"
	"crypto/sha512"
	"fmt"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// Store is what the fixtures read and write a bucket with.
type Store interface {
	objectstore.Getter
	objectstore.Putter
}

// EnableReview commits an EnableReview entry with marker on the stored manifest
// of repoID, as docs/adr/0089-review-index.md describes it: a record for each
// live ref, a signed review state and schema version 3, or 4 if the manifest has a
// ref policy. It checks none of the conditions that the command has to check, and
// never retries.
func EnableReview(tb testing.TB, s Store, signer wal.Signer, repoID, marker string) manifest.Snapshot {
	tb.Helper()
	snap, next := read(tb, s, repoID)

	packed, err := reviewindex.NewRoot(repoID).Pack()
	if err != nil {
		tb.Fatal(err)
	}
	root := put(tb, s, "repos/"+repoID+"/review/"+ulid.New(time.Now()), packed[0].Bytes)
	records := make([]reviewindex.Record, len(next.GetRefs()))
	for i, r := range next.GetRefs() {
		key, err := reviewindex.RefKey(r.GetName())
		if err != nil {
			tb.Fatal(err)
		}
		records[i] = reviewindex.Record{Key: key, Seq: next.GetSeq()}
	}
	next.SchemaVersion = max(next.GetSchemaVersion(), manifest.ReviewSchemaVersion)
	next.Review = &margitv1.ReviewState{ThroughSeq: snap.Manifest.GetSeq(), Root: root}
	root = update(tb, s, repoID, next, records)
	next.Review = &margitv1.ReviewState{Marker: marker, ThroughSeq: next.GetSeq(), Root: root}
	return commit(tb, s, signer, repoID, snap, next, &margitv1.Entry{
		Body: &margitv1.Entry_EnableReview{EnableReview: &margitv1.EnableReview{Marker: marker}},
	})
}

// SetRefPolicy commits a SetRefPolicy entry with p on the stored manifest of
// repoID, as docs/adr/0093-ref-policy.md describes it: a signed policy and schema
// version 4, or 5 if the manifest already has that. p needs a revision that the
// stored policy doesn't have. A complete review index stays complete, whatever the
// marker. It never retries.
func SetRefPolicy(tb testing.TB, s Store, signer wal.Signer, repoID string, p *margitv1.RefPolicy) manifest.Snapshot {
	tb.Helper()
	snap, next := read(tb, s, repoID)
	next.SchemaVersion, next.RefPolicy = max(next.GetSchemaVersion(), manifest.RefPolicySchemaVersion), proto.CloneOf(p)
	if r := next.GetReview(); r != nil && r.GetThroughSeq() == snap.Manifest.GetSeq() {
		r.ThroughSeq = next.GetSeq()
	}
	return commit(tb, s, signer, repoID, snap, next, &margitv1.Entry{
		Body: &margitv1.Entry_SetRefPolicy{SetRefPolicy: &margitv1.SetRefPolicy{Old: snap.Manifest.GetRefPolicy(), New: next.GetRefPolicy()}},
	})
}

// RaiseVersion commits an entry that changes nothing on the stored manifest of repoID
// and raises it to schema version 5, as the first automatic version does
// (docs/adr/0112-automatic-pull-request-versions.md). The review index must be
// complete. wal.Encode signs no automatic version, so the index gets none. It never
// retries.
func RaiseVersion(tb testing.TB, s Store, signer wal.Signer, repoID string) manifest.Snapshot {
	tb.Helper()
	snap, next := read(tb, s, repoID)
	r := next.GetReview()
	if r == nil || r.GetThroughSeq() != snap.Manifest.GetSeq() {
		tb.Fatalf("review state %v at seq %d, want a complete index", r, snap.Manifest.GetSeq())
	}
	next.SchemaVersion, r.ThroughSeq = manifest.AutomaticSchemaVersion, next.GetSeq()
	return commit(tb, s, signer, repoID, snap, next, &margitv1.Entry{
		Body: &margitv1.Entry_SetVisibility{SetVisibility: &margitv1.SetVisibility{Old: next.GetVisibility(), New: next.GetVisibility()}},
	})
}

// ReportCheck commits e, which has a ReportCheck body, on the stored manifest of
// repoID, as docs/adr/0098-required-status-checks.md describes it: the entry and
// its record in the review index, which must be complete. It fills in the
// sequence, time, repository and hashes of e. It doesn't check that the
// repository has the commit or that the result replaces the current one, and
// never retries.
func ReportCheck(tb testing.TB, s Store, signer wal.Signer, repoID string, e *margitv1.Entry) manifest.Snapshot {
	tb.Helper()
	snap, next := read(tb, s, repoID)
	r := next.GetReview()
	if r == nil || r.GetThroughSeq() != snap.Manifest.GetSeq() {
		tb.Fatalf("review state %v at seq %d, want a complete index", r, snap.Manifest.GetSeq())
	}
	rec, err := reviewindex.CheckResultRecord(e.GetReportCheck().GetCommit(), next.GetSeq(), e.GetReportCheck().GetResult())
	if err != nil {
		tb.Fatal(err)
	}
	r.Root = update(tb, s, repoID, next, []reviewindex.Record{rec})
	r.ThroughSeq = next.GetSeq()
	return commit(tb, s, signer, repoID, snap, next, e)
}

// AddReviewRecord commits rec in the review index of repoID, which must be complete,
// with an entry that changes nothing else. It fills in the sequence, which a pull
// request record doesn't have, and doesn't check the value, so a test can store one
// that no writer would. It never retries.
func AddReviewRecord(tb testing.TB, s Store, signer wal.Signer, repoID string, rec reviewindex.Record) manifest.Snapshot {
	tb.Helper()
	snap, next := read(tb, s, repoID)
	r := next.GetReview()
	if r == nil || r.GetThroughSeq() != snap.Manifest.GetSeq() {
		tb.Fatalf("review state %v at seq %d, want a complete index", r, snap.Manifest.GetSeq())
	}

	// A pull request record, whose keys start with 3, has no sequence.
	if len(rec.Key) == 0 || rec.Key[0] != 3 {
		rec.Seq = next.GetSeq()
	}
	r.Root = update(tb, s, repoID, next, []reviewindex.Record{rec})
	r.ThroughSeq = next.GetSeq()
	return commit(tb, s, signer, repoID, snap, next, &margitv1.Entry{
		Body: &margitv1.Entry_SetVisibility{SetVisibility: &margitv1.SetVisibility{Old: next.GetVisibility(), New: next.GetVisibility()}},
	})
}

// SetReviewRoot commits root as the whole review index of repoID, with an entry that
// changes nothing else. The caller has stored every node of the new index and built it
// from the one in snap, which must be complete. It fails if the stored manifest is no
// longer snap, and never retries.
func SetReviewRoot(tb testing.TB, s Store, signer wal.Signer, repoID string, snap manifest.Snapshot, root *margitv1.ObjectRef) manifest.Snapshot { //nolint:revive // argument-limit: AddReviewRecord with the manifest that the root was built from.
	tb.Helper()
	next := proto.CloneOf(snap.Manifest)
	next.Seq++
	r := next.GetReview()
	if r == nil || r.GetThroughSeq() != snap.Manifest.GetSeq() {
		tb.Fatalf("review state %v at seq %d, want a complete index", r, snap.Manifest.GetSeq())
	}
	r.Root, r.ThroughSeq = root, next.GetSeq()
	return commit(tb, s, signer, repoID, snap, next, &margitv1.Entry{
		Body: &margitv1.Entry_SetVisibility{SetVisibility: &margitv1.SetVisibility{Old: next.GetVisibility(), New: next.GetVisibility()}},
	})
}

// ReviewManifest stores one leaf with records, which must be in key order, and
// returns a manifest of repoID at seq whose complete index is that leaf. It doesn't
// store the manifest. With version 5 the leaf can hold automatic versions.
func ReviewManifest(tb testing.TB, s Store, repoID, marker string, version uint32, seq uint64, records ...reviewindex.Record) *margitv1.Manifest { //nolint:revive // argument-limit: every value differs between tests.
	tb.Helper()
	n := &margitv1.ReviewNode{SchemaVersion: 1, RepoId: repoID}
	for _, r := range records {
		n.Records = append(n.Records, &margitv1.ReviewRecord{Key: r.Key, Seq: r.Seq, Value: r.UncheckedValue})
	}
	b, err := proto.Marshal(n)
	if err != nil {
		tb.Fatal(err)
	}
	root := put(tb, s, "repos/"+repoID+"/review/"+ulid.New(time.Now()), b)
	return &margitv1.Manifest{SchemaVersion: version, Seq: seq, Review: &margitv1.ReviewState{Marker: marker, ThroughSeq: seq, Root: root}}
}

// update stores the nodes that add records to the index of m and returns the new
// root.
func update(tb testing.TB, s Store, repoID string, m *margitv1.Manifest, records []reviewindex.Record) *margitv1.ObjectRef {
	tb.Helper()
	root, nodes, err := reviewindex.Update(tb.Context(), s, reviewindex.Tree{RepoID: repoID, ManifestVersion: m.GetSchemaVersion(), Review: m.GetReview()}, records)
	if err != nil {
		tb.Fatal(err)
	}
	for _, n := range nodes {
		put(tb, s, n.Ref.GetKey(), n.Bytes)
	}
	return root
}

// read returns the stored manifest of repoID and a copy at the next seq.
func read(tb testing.TB, s Store, repoID string) (manifest.Snapshot, *margitv1.Manifest) {
	tb.Helper()
	snap, err := manifest.Read(tb.Context(), s, repoID)
	if err != nil {
		tb.Fatal(err)
	}
	next := proto.CloneOf(snap.Manifest)
	next.Seq++
	return snap, next
}

// put stores b under a new key.
func put(tb testing.TB, s Store, key string, b []byte) *margitv1.ObjectRef {
	tb.Helper()
	if _, err := s.Put(tb.Context(), key, bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
		tb.Fatal(err)
	}
	sum := sha512.Sum384(b)
	return &margitv1.ObjectRef{Key: key, Size: uint64(len(b)), Sha384: sum[:]}
}

// commit signs e for next, stores it and replaces snap with next.
func commit(tb testing.TB, s Store, signer wal.Signer, repoID string, snap manifest.Snapshot, next *margitv1.Manifest, e *margitv1.Entry) manifest.Snapshot { //nolint:revive // argument-limit: a commit needs all of them.
	tb.Helper()
	now := time.Now()
	e.Seq, e.RepoId, e.Time = next.GetSeq(), repoID, timestamppb.New(now)
	var err error
	if e.StateSha384, err = wal.StateHash(next); err != nil {
		tb.Fatal(err)
	}
	if next.GetReview() != nil {
		if e.ReviewSha384, err = wal.ReviewHash(repoID, next); err != nil {
			tb.Fatal(err)
		}
	}
	if next.GetRefPolicy() != nil {
		if e.RefPolicySha384, err = wal.RefPolicyHash(next.GetRefPolicy()); err != nil {
			tb.Fatal(err)
		}
	}
	b, err := wal.Encode(e, signer)
	if err != nil {
		tb.Fatal(err)
	}
	next.Entries = append(next.Entries, put(tb, s, fmt.Sprintf("repos/%s/wal/%020d-%s", repoID, e.GetSeq(), ulid.New(now)), b))

	next.WriterToken = make([]byte, 16)
	// crypto/rand.Read never returns an error.
	_, _ = rand.Read(next.GetWriterToken())
	if b, err = manifest.Encode(repoID, next); err != nil {
		tb.Fatal(err)
	}
	v, err := s.Put(tb.Context(), manifest.Key(repoID), bytes.NewReader(b), int64(len(b)), objectstore.IfMatch(snap.Version))
	if err != nil {
		tb.Fatal(err)
	}
	return manifest.Snapshot{Manifest: next, Version: v}
}
