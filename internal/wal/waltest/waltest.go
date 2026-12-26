// Package waltest provides repository states for tests that no command can
// create yet.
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
	root, nodes, err := reviewindex.Update(tb.Context(), s, repoID, root, snap.Manifest.GetSeq(), records)
	if err != nil {
		tb.Fatal(err)
	}
	for _, n := range nodes {
		put(tb, s, n.Ref.GetKey(), n.Bytes)
	}
	next.SchemaVersion = max(next.GetSchemaVersion(), manifest.ReviewSchemaVersion)
	next.Review = &margitv1.ReviewState{Marker: marker, ThroughSeq: next.GetSeq(), Root: root}
	return commit(tb, s, signer, repoID, snap, next, &margitv1.Entry{
		Body: &margitv1.Entry_EnableReview{EnableReview: &margitv1.EnableReview{Marker: marker}},
	})
}

// SetRefPolicy commits a SetRefPolicy entry with p on the stored manifest of
// repoID, as docs/adr/0093-ref-policy.md describes it: a signed policy and schema
// version 4. p needs a revision that the stored policy doesn't have. A complete
// review index stays complete, whatever the marker. It never retries.
func SetRefPolicy(tb testing.TB, s Store, signer wal.Signer, repoID string, p *margitv1.RefPolicy) manifest.Snapshot {
	tb.Helper()
	snap, next := read(tb, s, repoID)
	next.SchemaVersion, next.RefPolicy = manifest.RefPolicySchemaVersion, proto.CloneOf(p)
	if r := next.GetReview(); r != nil && r.GetThroughSeq() == snap.Manifest.GetSeq() {
		r.ThroughSeq = next.GetSeq()
	}
	return commit(tb, s, signer, repoID, snap, next, &margitv1.Entry{
		Body: &margitv1.Entry_SetRefPolicy{SetRefPolicy: &margitv1.SetRefPolicy{Old: snap.Manifest.GetRefPolicy(), New: next.GetRefPolicy()}},
	})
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
