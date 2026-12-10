package wal_test

import (
	"bytes"
	"crypto/sha512"
	"errors"
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// stored writes an encoded push entry and returns the store and its descriptor.
func stored(t *testing.T) (*fake.Store, *margitv1.ObjectRef) {
	t.Helper()
	b, err := wal.Encode(push())
	if err != nil {
		t.Fatal(err)
	}
	s := fake.New(nil)
	key := "repos/r/wal/00000000000000000004-01JF0000000000000000000000"
	if _, err := s.Put(t.Context(), key, bytes.NewReader(b), int64(len(b)), objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}
	sum := sha512.Sum384(b)
	return s, &margitv1.ObjectRef{Key: key, Size: uint64(len(b)), Sha384: sum[:]}
}

func TestRead(t *testing.T) {
	s, ref := stored(t)
	_, e, err := wal.Read(t.Context(), s, ref)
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
			if _, _, err := wal.Read(t.Context(), s, ref); !errors.Is(err, wal.ErrCorrupt) {
				t.Fatalf("got %v, want ErrCorrupt", err)
			}
		})
	}
}

// An object with trailing bytes past a valid entry fails, even though its
// first ref.Size bytes match the hash.
func TestReadTrailingBytes(t *testing.T) {
	b, err := wal.Encode(push())
	if err != nil {
		t.Fatal(err)
	}
	s := fake.New(nil)
	long := append(slices.Clone(b), 'x')
	if _, err := s.Put(t.Context(), "repos/r/wal/long", bytes.NewReader(long), int64(len(long)), objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}
	sum := sha512.Sum384(b)
	ref := &margitv1.ObjectRef{Key: "repos/r/wal/long", Size: uint64(len(b)), Sha384: sum[:]}
	if _, _, err := wal.Read(t.Context(), s, ref); !errors.Is(err, wal.ErrCorrupt) {
		t.Fatalf("got %v, want ErrCorrupt", err)
	}
}

func TestReadErrors(t *testing.T) {
	s, ref := stored(t)
	missing := &margitv1.ObjectRef{Key: "repos/r/wal/missing", Size: ref.GetSize(), Sha384: ref.GetSha384()}
	if _, _, err := wal.Read(t.Context(), s, missing); !errors.Is(err, objectstore.ErrNotFound) {
		t.Errorf("missing entry: got %v, want ErrNotFound", err)
	}

	// Matching size and hash over bytes that aren't a SignedEntry.
	bad := []byte{0xff}
	if _, err := s.Put(t.Context(), "repos/r/wal/bad", bytes.NewReader(bad), 1, objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}
	sum := sha512.Sum384(bad)
	ref = &margitv1.ObjectRef{Key: "repos/r/wal/bad", Size: 1, Sha384: sum[:]}
	if _, _, err := wal.Read(t.Context(), s, ref); err == nil || errors.Is(err, wal.ErrCorrupt) {
		t.Errorf("undecodable entry: got %v, want a decode error", err)
	}
}
