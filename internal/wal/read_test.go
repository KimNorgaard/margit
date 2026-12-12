package wal_test

import (
	"bytes"
	"context"
	"crypto/sha512"
	"errors"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// stored writes an encoded push entry and returns the store and its descriptor.
func stored(t *testing.T) (*fake.Store, *margitv1.ObjectRef) {
	t.Helper()
	b, err := wal.Encode(push(), signingtest.Signer())
	if err != nil {
		t.Fatal(err)
	}
	s := fake.New(nil)
	key := "repos/" + repo + "/wal/00000000000000000004-01JF0000000000000000000000"
	if _, err := s.Put(t.Context(), key, bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}
	sum := sha512.Sum384(b)
	return s, &margitv1.ObjectRef{Key: key, Size: uint64(len(b)), Sha384: sum[:]}
}

func TestRead(t *testing.T) {
	s, ref := stored(t)
	_, e, err := wal.Read(t.Context(), s, signingtest.Verifier(t, fake.New(time.Now)), repo, ref)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if !proto.Equal(e, push()) {
		t.Fatalf("entry = %v, want %v", e, push())
	}
}

func TestReadCorrupt(t *testing.T) {
	tests := map[string]struct {
		rule   *fake.Rule
		adjust func(*margitv1.ObjectRef)
	}{
		"truncated":      {rule: &fake.Rule{Op: fake.OpGet, Fault: fake.Truncate(5)}},
		"flipped byte":   {rule: &fake.Rule{Op: fake.OpGet, Fault: fake.Corrupt()}},
		"size too small": {adjust: func(r *margitv1.ObjectRef) { r.Size-- }},
		"size too large": {adjust: func(r *margitv1.ObjectRef) { r.Size++ }},
		"wrong hash":     {adjust: func(r *margitv1.ObjectRef) { r.Sha384[0] ^= 1 }},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			s, ref := stored(t)
			if tt.rule != nil {
				s.Add(*tt.rule)
			}
			if tt.adjust != nil {
				tt.adjust(ref)
			}
			if _, _, err := wal.Read(t.Context(), s, signingtest.Verifier(t, fake.New(time.Now)), repo, ref); !errors.Is(err, wal.ErrCorrupt) {
				t.Fatalf("got %v, want ErrCorrupt", err)
			}
		})
	}
}

// An object with trailing bytes past a valid entry fails, even though its
// first ref.Size bytes match the hash.
func TestReadTrailingBytes(t *testing.T) {
	b, err := wal.Encode(push(), signingtest.Signer())
	if err != nil {
		t.Fatal(err)
	}
	s := fake.New(nil)
	key := "repos/" + repo + "/wal/00000000000000000004-01JF0000000000000000000000"
	long := append(slices.Clone(b), 'x')
	if _, err := s.Put(t.Context(), key, bytes.NewReader(long), int64(len(long)), objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}
	sum := sha512.Sum384(b)
	ref := &margitv1.ObjectRef{Key: key, Size: uint64(len(b)), Sha384: sum[:]}
	if _, _, err := wal.Read(t.Context(), s, signingtest.Verifier(t, fake.New(time.Now)), repo, ref); !errors.Is(err, wal.ErrCorrupt) {
		t.Fatalf("got %v, want ErrCorrupt", err)
	}
}

// storeAt writes b under key and returns its descriptor.
func storeAt(t *testing.T, s *fake.Store, key string, b []byte) *margitv1.ObjectRef {
	t.Helper()
	if _, err := s.Put(t.Context(), key, bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}
	sum := sha512.Sum384(b)
	return &margitv1.ObjectRef{Key: key, Size: uint64(len(b)), Sha384: sum[:]}
}

func TestReadSignatures(t *testing.T) {
	b, err := wal.Encode(push(), signingtest.Signer())
	if err != nil {
		t.Fatal(err)
	}
	se, _, err := wal.Decode(b)
	if err != nil {
		t.Fatal(err)
	}
	key := "repos/" + repo + "/wal/00000000000000000004-01JF0000000000000000000000"

	flipped := proto.CloneOf(se)
	flipped.GetSignatures()[0].GetValue()[10] ^= 1
	unsigned := proto.CloneOf(se)
	unsigned.Signatures = nil
	// Undecodable entry bytes under copied signatures: verification must fail
	// before the entry is decoded.
	garbage := proto.CloneOf(se)
	garbage.Entry = []byte{0xff}

	for name, bad := range map[string]*margitv1.SignedEntry{
		"flipped signature": flipped,
		"no signatures":     unsigned,
		"garbage entry":     garbage,
	} {
		b, err := proto.Marshal(bad)
		if err != nil {
			t.Fatal(err)
		}
		s := fake.New(nil)
		ref := storeAt(t, s, key, b)
		if _, _, err := wal.Read(t.Context(), s, signingtest.Verifier(t, fake.New(time.Now)), repo, ref); !errors.Is(err, signing.ErrSignature) {
			t.Errorf("%s: got %v, want ErrSignature", name, err)
		}
	}
}

func TestReadWrongPlace(t *testing.T) {
	b, err := wal.Encode(push(), signingtest.Signer())
	if err != nil {
		t.Fatal(err)
	}
	const other = "01JF1111111111111111111111"
	ulid := "-01JF0000000000000000000000"
	tests := map[string]struct {
		repo, key string
	}{
		// Another repository's manifest names this repository's entry.
		"read as another repository":   {other, "repos/" + repo + "/wal/00000000000000000004" + ulid},
		"copied to another repository": {other, "repos/" + other + "/wal/00000000000000000004" + ulid},
		"wrong seq":                    {repo, "repos/" + repo + "/wal/00000000000000000005" + ulid},
		"not a WAL key":                {repo, "repos/" + repo + "/packs/00000000000000000004" + ulid},
	}
	for name, tt := range tests {
		s := fake.New(nil)
		ref := storeAt(t, s, tt.key, b)
		if _, _, err := wal.Read(t.Context(), s, signingtest.Verifier(t, fake.New(time.Now)), tt.repo, ref); !errors.Is(err, wal.ErrCorrupt) {
			t.Errorf("%s: got %v, want ErrCorrupt", name, err)
		}
	}
}

func TestReadErrors(t *testing.T) {
	s, ref := stored(t)
	missing := &margitv1.ObjectRef{Key: "repos/r/wal/missing", Size: ref.GetSize(), Sha384: ref.GetSha384()}
	if _, _, err := wal.Read(t.Context(), s, signingtest.Verifier(t, fake.New(time.Now)), repo, missing); !errors.Is(err, objectstore.ErrNotFound) {
		t.Errorf("missing entry: got %v, want ErrNotFound", err)
	}

	// Matching size and hash over bytes that aren't a SignedEntry.
	bad := []byte{0xff}
	if _, err := s.Put(t.Context(), "repos/r/wal/bad", bytes.NewReader(bad), 1, objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}
	sum := sha512.Sum384(bad)
	ref = &margitv1.ObjectRef{Key: "repos/r/wal/bad", Size: 1, Sha384: sum[:]}
	if _, _, err := wal.Read(t.Context(), s, signingtest.Verifier(t, fake.New(time.Now)), repo, ref); err == nil || errors.Is(err, wal.ErrCorrupt) {
		t.Errorf("undecodable entry: got %v, want a decode error", err)
	}
}

// scopeVerifier accepts every signature in one scope and none in others.
type scopeVerifier string

func (v scopeVerifier) Verify(_ context.Context, scope string, _ []byte, _ []*margitv1.Signature) error {
	if scope != string(v) {
		return signing.ErrSignature
	}
	return nil
}

// A revoked key's endorsement covers one repository, so Read verifies in the
// repository's scope.
func TestReadScope(t *testing.T) {
	s, ref := stored(t)
	if _, _, err := wal.Read(t.Context(), s, scopeVerifier(repo), repo, ref); err != nil {
		t.Fatalf("Read: %v", err)
	}
}
