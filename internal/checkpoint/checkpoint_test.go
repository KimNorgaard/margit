package checkpoint_test

import (
	"bytes"
	"crypto/sha512"
	"errors"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/checkpoint"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/ulid"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

var (
	repoID  = ulid.New(time.UnixMilli(1))
	otherID = ulid.New(time.UnixMilli(2))
)

func valid() *margitv1.Checkpoint {
	return &margitv1.Checkpoint{
		SchemaVersion: checkpoint.SchemaVersion,
		RepoId:        repoID,
		Entries:       []*margitv1.ObjectRef{{Key: "repos/" + repoID + "/wal/00000000000000000001-a", Size: 9, Sha384: []byte{3}}},
		Replaced: []*margitv1.Pack{{
			Data:  &margitv1.ObjectRef{Key: "repos/" + repoID + "/packs/a.pack", Size: 10, Sha384: []byte{1}},
			Index: &margitv1.ObjectRef{Key: "repos/" + repoID + "/packs/a.idx", Size: 5, Sha384: []byte{2}},
		}},
		Previous: &margitv1.ObjectRef{Key: "repos/" + repoID + "/checkpoints/b", Size: 7, Sha384: []byte{4}},
	}
}

// unknownField is field 99, which no Checkpoint version defines.
func unknownField() []byte {
	b := protowire.AppendTag(nil, 99, protowire.BytesType)
	return protowire.AppendBytes(b, []byte("from a newer release"))
}

func TestKey(t *testing.T) {
	if got := checkpoint.Key("r", "c"); got != "repos/r/checkpoints/c" {
		t.Fatalf("Key = %q", got)
	}
}

func TestRoundTrip(t *testing.T) {
	c := valid()
	b, err := checkpoint.Encode(c)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	got, err := checkpoint.Decode(b)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if !proto.Equal(got, c) {
		t.Fatalf("Decode(Encode(c)) = %v, want %v", got, c)
	}
}

func TestSchemaVersion(t *testing.T) {
	for _, v := range []uint32{0, checkpoint.SchemaVersion + 1} {
		c := valid()
		c.SchemaVersion = v
		if _, err := checkpoint.Encode(c); !errors.Is(err, checkpoint.ErrSchemaVersion) {
			t.Errorf("Encode with version %d: got %v, want ErrSchemaVersion", v, err)
		}
		b, err := proto.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := checkpoint.Decode(b); !errors.Is(err, checkpoint.ErrSchemaVersion) {
			t.Errorf("Decode with version %d: got %v, want ErrSchemaVersion", v, err)
		}
	}
}

func TestRepoID(t *testing.T) {
	for _, id := range []string{"", "r", "../" + repoID} {
		c := valid()
		c.RepoId = id
		if _, err := checkpoint.Encode(c); !errors.Is(err, checkpoint.ErrRepoID) {
			t.Errorf("Encode with repo ID %q: got %v, want ErrRepoID", id, err)
		}
		b, err := proto.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := checkpoint.Decode(b); !errors.Is(err, checkpoint.ErrRepoID) {
			t.Errorf("Decode with repo ID %q: got %v, want ErrRepoID", id, err)
		}
	}
}

func TestUnknownFieldKept(t *testing.T) {
	b, err := checkpoint.Encode(valid())
	if err != nil {
		t.Fatal(err)
	}
	c, err := checkpoint.Decode(append(b, unknownField()...))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	out, err := checkpoint.Encode(c)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if !bytes.Contains(out, unknownField()) {
		t.Fatal("unknown field lost on rewrite")
	}
}

func TestDecodeGarbage(t *testing.T) {
	if _, err := checkpoint.Decode([]byte{0xff}); err == nil {
		t.Fatal("Decode of garbage succeeded")
	}
}

// put stores body under a fresh checkpoint key of repo and returns its
// reference.
func put(t *testing.T, s *fake.Store, repo string, body []byte) *margitv1.ObjectRef {
	t.Helper()
	key := checkpoint.Key(repo, ulid.New(time.Now()))
	if _, err := s.Put(t.Context(), key, bytes.NewReader(body), int64(len(body)), objectstore.CreateOnly()); err != nil {
		t.Fatal(err)
	}
	sum := sha512.Sum384(body)
	return &margitv1.ObjectRef{Key: key, Size: uint64(len(body)), Sha384: sum[:]}
}

func encode(t *testing.T, c *margitv1.Checkpoint) []byte {
	t.Helper()
	b, err := checkpoint.Encode(c)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestRead(t *testing.T) {
	s := fake.New(nil)
	c := valid()
	ref := put(t, s, repoID, encode(t, c))

	got, err := checkpoint.Read(t.Context(), s, repoID, ref)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if !proto.Equal(got, c) {
		t.Fatalf("Read = %v, want %v", got, c)
	}
}

func TestReadErrors(t *testing.T) {
	s := fake.New(nil)
	good := put(t, s, repoID, encode(t, valid()))

	other := valid()
	other.RepoId = otherID
	// The other repository's checkpoint, stored under this repository's key.
	foreign := put(t, s, repoID, encode(t, other))

	newer := valid()
	newer.SchemaVersion = checkpoint.SchemaVersion + 1
	b, err := proto.Marshal(newer)
	if err != nil {
		t.Fatal(err)
	}
	newerRef := put(t, s, repoID, b)

	// Matching size and hash over bytes that aren't a Checkpoint.
	junk := put(t, s, repoID, []byte{0xff})

	short := proto.CloneOf(good)
	short.Size--
	long := proto.CloneOf(good)
	long.Size++
	badHash := proto.CloneOf(good)
	badHash.Sha384 = bytes.Repeat([]byte{9}, 48)
	missing := proto.CloneOf(good)
	missing.Key = checkpoint.Key(repoID, ulid.New(time.Now()))

	keyed := func(key string) *margitv1.ObjectRef {
		r := proto.CloneOf(good)
		r.Key = key
		return r
	}

	for _, tc := range []struct {
		name   string
		repo   string
		ref    *margitv1.ObjectRef
		target error
	}{
		{"short", repoID, short, checkpoint.ErrCorrupt},
		{"undecodable", repoID, junk, checkpoint.ErrCorrupt},
		{"long", repoID, long, checkpoint.ErrCorrupt},
		{"hash", repoID, badHash, checkpoint.ErrCorrupt},
		{"other repository's ID", repoID, foreign, checkpoint.ErrCorrupt},
		{"key in another repository", otherID, good, checkpoint.ErrCorrupt},
		{"key outside checkpoints", repoID, keyed("repos/" + repoID + "/packs/" + ulid.New(time.Now()) + ".pack"), checkpoint.ErrCorrupt},
		{"key with a path", repoID, keyed(checkpoint.Key(repoID, "../manifest")), checkpoint.ErrCorrupt},
		{"invalid repository ID", "r", keyed(checkpoint.Key("r", ulid.New(time.Now()))), checkpoint.ErrCorrupt},
		{"schema version", repoID, newerRef, checkpoint.ErrSchemaVersion},
		{"missing", repoID, missing, objectstore.ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := checkpoint.Read(t.Context(), s, tc.repo, tc.ref); !errors.Is(err, tc.target) {
				t.Fatalf("Read: got %v, want %v", err, tc.target)
			}
		})
	}
}

func FuzzDecode(f *testing.F) {
	b, err := checkpoint.Encode(valid())
	if err != nil {
		f.Fatal(err)
	}
	f.Add(b)
	f.Add(append(b, unknownField()...))
	f.Fuzz(func(t *testing.T, b []byte) {
		c, err := checkpoint.Decode(b)
		if err != nil {
			return
		}
		out, err := checkpoint.Encode(c)
		if err != nil {
			t.Fatalf("Encode of a decoded checkpoint: %v", err)
		}
		c2, err := checkpoint.Decode(out)
		if err != nil {
			t.Fatalf("Decode of a re-encoded checkpoint: %v", err)
		}
		if !proto.Equal(c, c2) {
			t.Fatalf("re-encoded checkpoint differs: %v, want %v", c2, c)
		}
	})
}
