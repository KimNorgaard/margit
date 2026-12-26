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

// EnableReview commits an EnableReview entry with marker on the stored manifest
// of repoID, as docs/adr/0089-review-index.md describes it: a record for each
// live ref, a signed review state and schema version 3. It checks none of the
// conditions that the command has to check, and never retries.
func EnableReview(tb testing.TB, s interface {
	objectstore.Getter
	objectstore.Putter
}, signer wal.Signer, repoID, marker string,
) manifest.Snapshot {
	tb.Helper()
	put := func(key string, b []byte, cond objectstore.Condition) objectstore.Version {
		tb.Helper()
		v, err := s.Put(tb.Context(), key, bytes.NewReader(b), int64(len(b)), cond)
		if err != nil {
			tb.Fatal(err)
		}
		return v
	}
	ref := func(key string, b []byte) *margitv1.ObjectRef {
		sum := sha512.Sum384(b)
		return &margitv1.ObjectRef{Key: key, Size: uint64(len(b)), Sha384: sum[:]}
	}
	snap, err := manifest.Read(tb.Context(), s, repoID)
	if err != nil {
		tb.Fatal(err)
	}
	next := proto.CloneOf(snap.Manifest)
	next.Seq++

	packed, err := reviewindex.NewRoot(repoID).Pack()
	if err != nil {
		tb.Fatal(err)
	}
	root := ref("repos/"+repoID+"/review/"+ulid.New(time.Now()), packed[0].Bytes)
	put(root.GetKey(), packed[0].Bytes, objectstore.CreateOnly())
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
		put(n.Ref.GetKey(), n.Bytes, objectstore.CreateOnly())
	}
	next.SchemaVersion = manifest.ReviewSchemaVersion
	next.Review = &margitv1.ReviewState{Marker: marker, ThroughSeq: next.GetSeq(), Root: root}

	now := time.Now()
	e := &margitv1.Entry{
		Seq: next.GetSeq(), RepoId: repoID, Time: timestamppb.New(now),
		Body: &margitv1.Entry_EnableReview{EnableReview: &margitv1.EnableReview{Marker: marker}},
	}
	if e.StateSha384, err = wal.StateHash(next); err != nil {
		tb.Fatal(err)
	}
	if e.ReviewSha384, err = wal.ReviewHash(repoID, next); err != nil {
		tb.Fatal(err)
	}
	b, err := wal.Encode(e, signer)
	if err != nil {
		tb.Fatal(err)
	}
	entry := ref(fmt.Sprintf("repos/%s/wal/%020d-%s", repoID, e.GetSeq(), ulid.New(now)), b)
	put(entry.GetKey(), b, objectstore.CreateOnly())
	next.Entries = append(next.Entries, entry)

	next.WriterToken = make([]byte, 16)
	// crypto/rand.Read never returns an error.
	_, _ = rand.Read(next.GetWriterToken())
	if b, err = manifest.Encode(repoID, next); err != nil {
		tb.Fatal(err)
	}
	return manifest.Snapshot{Manifest: next, Version: put(manifest.Key(repoID), b, objectstore.IfMatch(snap.Version))}
}
