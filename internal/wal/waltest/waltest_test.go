package waltest_test

import (
	"bytes"
	"testing"
	"testing/synctest"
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
