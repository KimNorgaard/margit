package wal_test

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

func filler(i int) *margitv1.Ref {
	return &margitv1.Ref{Name: fmt.Appendf(nil, "refs/heads/b%06d", i), Oid: oidA}
}

// grow adds refs ahead of m's refs until m encodes to more than size bytes,
// by at most one ref.
func grow(m *margitv1.Manifest, size int) {
	per := proto.Size(&margitv1.Manifest{Refs: []*margitv1.Ref{filler(0)}})
	n := (size-proto.Size(m))/per + 1
	refs := make([]*margitv1.Ref, 0, n+len(m.GetRefs()))
	for i := range n {
		refs = append(refs, filler(i))
	}
	refs = append(refs, m.GetRefs()...)
	m.Refs = refs
}

// sized stores setup's manifest grown past size and returns its snapshot.
func sized(t *testing.T, s *fake.Store, size int) manifest.Snapshot {
	t.Helper()
	snap := setup(t, s)
	m := proto.CloneOf(snap.Manifest)
	// A real token is 16 bytes, so a push doesn't grow it.
	m.WriterToken = make([]byte, 16)
	grow(m, size)
	put(t, s, m, objectstore.IfMatch(snap.Version))
	return read(t, s)
}

func pack() *wal.Pack {
	return &wal.Pack{Data: strings.NewReader("d"), Index: strings.NewReader("i")}
}

// TestPushManifestSize checks that Push refuses a push that grows the
// manifest past the cap, and lets one through that shrinks a manifest
// already above it.
func TestPushManifestSize(t *testing.T) {
	create := []*margitv1.RefUpdate{{Ref: []byte("refs/heads/new"), NewOid: oidB}}
	// Five refs outweigh the entry the push adds.
	remove := make([]*margitv1.RefUpdate, 0, 5)
	for i := range 5 {
		remove = append(remove, &margitv1.RefUpdate{Ref: filler(i).GetName(), OldOid: oidA})
	}
	for name, tc := range map[string]struct {
		size    int
		updates []*margitv1.RefUpdate
		pack    *wal.Pack
		want    error
	}{
		"below the cap":    {size: wal.MaxManifestSize / 2, updates: create, pack: pack()},
		"grows past it":    {size: wal.MaxManifestSize - 100, updates: create, pack: pack(), want: wal.ErrManifestTooLarge},
		"grows above it":   {size: wal.MaxManifestSize + 1000, updates: create, want: wal.ErrManifestTooLarge},
		"moves above it":   {size: wal.MaxManifestSize + 1000, updates: move(oidA, oidB), want: wal.ErrManifestTooLarge},
		"shrinks above it": {size: wal.MaxManifestSize + 1000, updates: remove},
	} {
		t.Run(name, func(t *testing.T) {
			s := fake.New(nil)
			snap := sized(t, s, tc.size)
			if above := proto.Size(snap.Manifest) > wal.MaxManifestSize; above != (tc.size > wal.MaxManifestSize) {
				t.Fatalf("stored manifest above the cap: %v", above)
			}
			_, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).Push(t.Context(), wal.Actor{}, repo, snap, tc.updates, tc.pack, nil)
			if err != tc.want { //nolint:errorlint // ErrManifestTooLarge is returned unwrapped.
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			committed := read(t, s).Version != snap.Version
			if committed != (tc.want == nil) {
				t.Fatalf("committed %v with error %v", committed, err)
			}
		})
	}
}

// TestPushManifestSizeExact checks that a push may write a manifest of exactly
// the cap, checksum included, and none of one byte more.
func TestPushManifestSizeExact(t *testing.T) {
	create := []*margitv1.RefUpdate{{Ref: []byte("refs/heads/new"), NewOid: oidB}}

	// try pushes to a manifest that encodes to size bytes, and returns the size
	// of the manifest that the push wrote.
	try := func(size int) (int, error) {
		t.Helper()
		s := fake.New(nil)
		m := proto.CloneOf(setup(t, s).Manifest)
		m.WriterToken = make([]byte, 16)
		grow(m, size-600)
		pad := &margitv1.Ref{Name: []byte("refs/heads/p" + strings.Repeat("p", 200)), Oid: oidA}
		m.Refs = append(m.Refs, pad)
		pad.Name = append(pad.Name, bytes.Repeat([]byte("p"), size-manifest.Size(m))...)
		if got := manifest.Size(m); got != size {
			t.Fatalf("built a manifest of %d bytes, want %d", got, size)
		}
		put(t, s, m, objectstore.IfMatch(read(t, s).Version))
		got, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).Push(t.Context(), wal.Actor{}, repo, read(t, s), create, nil, nil)
		if err != nil {
			return 0, err
		}
		o, err := s.Get(t.Context(), manifest.Key(repo), "")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = o.Body.Close() }()
		stored, err := io.ReadAll(o.Body)
		if err != nil || len(stored) != manifest.Size(got.Manifest) {
			t.Fatalf("stored %d bytes, want %d: %v", len(stored), manifest.Size(got.Manifest), err)
		}
		return len(stored), nil
	}

	const small = 100_000
	n, err := try(small)
	if err != nil {
		t.Fatal(err)
	}
	fits := wal.MaxManifestSize - (n - small)
	if n, err := try(fits); err != nil || n != wal.MaxManifestSize {
		t.Errorf("a push that writes the cap: %d bytes, %v", n, err)
	}
	if _, err := try(fits + 1); err != wal.ErrManifestTooLarge { //nolint:errorlint // It is returned unwrapped.
		t.Errorf("a push that writes a byte more: %v, want ErrManifestTooLarge", err)
	}
}

// TestPushManifestSizeUnchecked checks that the checksum a push adds to an old
// manifest counts as growth.
func TestPushManifestSizeUnchecked(t *testing.T) {
	s := fake.New(nil)
	snap := setup(t, s)
	m := proto.CloneOf(snap.Manifest)
	m.SchemaVersion, m.WriterToken = 1, make([]byte, 16)

	// The push removes a ref that outweighs its entry by less than a checksum.
	const entry = 145
	long := &margitv1.Ref{Name: []byte("refs/heads/" + strings.Repeat("x", entry-40)), Oid: oidA}
	m.Refs = append(m.Refs, long)
	grow(m, wal.MaxManifestSize)
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(t.Context(), manifest.Key(repo), bytes.NewReader(b), int64(len(b)), objectstore.IfMatch(snap.Version)); err != nil {
		t.Fatal(err)
	}
	remove := []*margitv1.RefUpdate{{Ref: long.GetName(), OldOid: oidA}}
	got, err := wal.NewWriter(s, guard(t, s), signingtest.Signer(), clock).Push(t.Context(), wal.Actor{}, repo, read(t, s), remove, nil, nil)
	if err != wal.ErrManifestTooLarge { //nolint:errorlint // It is returned unwrapped.
		t.Fatalf("got %v and a manifest of %d bytes over one of %d, want ErrManifestTooLarge", err, manifest.Size(got.Manifest), len(b))
	}
}

// TestPushManifestSizeAfterRebase checks that a push retried on a newer
// manifest is held to the cap too, and fails with ErrManifestTooLarge rather
// than ErrConflict.
func TestPushManifestSizeAfterRebase(t *testing.T) {
	s := fake.New(nil)
	snap := setup(t, s)
	r := &rival{writerStore: s, s: s, t: t, times: 1, write: func(t *testing.T, s *fake.Store) {
		t.Helper()
		back := read(t, s)
		m := proto.CloneOf(back.Manifest)
		m.Seq++
		m.WriterToken = []byte("rival")
		grow(m, wal.MaxManifestSize-100)
		b, err := wal.Encode(&margitv1.Entry{Seq: m.GetSeq(), RepoId: repo, StateSha384: wal.StateHash(m)}, signingtest.Signer())
		if err != nil {
			t.Fatal(err)
		}
		m.Entries = append(m.Entries, putEntry(t, s, m.GetSeq(), b))
		put(t, s, m, objectstore.IfMatch(back.Version))
	}}
	_, err := wal.NewWriter(r, guard(t, s), signingtest.Signer(), clock).Push(t.Context(), wal.Actor{}, repo, snap,
		[]*margitv1.RefUpdate{{Ref: []byte("refs/heads/new"), NewOid: oidB}}, pack(), noRecheck)
	if err != wal.ErrManifestTooLarge { //nolint:errorlint // ErrManifestTooLarge is returned unwrapped.
		t.Fatalf("got %v, want ErrManifestTooLarge", err)
	}
	if r.cas != 1 {
		t.Fatalf("%d CAS requests, want 1", r.cas)
	}
	if got := string(read(t, s).Manifest.GetWriterToken()); got != "rival" {
		t.Fatalf("manifest written by %q, want the rival", got)
	}
}
