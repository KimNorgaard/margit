package manifest_test

import (
	"bytes"
	"errors"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/manifest"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

func valid() *margitv1.Manifest {
	return &margitv1.Manifest{
		SchemaVersion: manifest.SchemaVersion,
		WriterToken:   bytes.Repeat([]byte{7}, 16),
		DefaultBranch: []byte("refs/heads/main"),
		Seq:           3,
		Refs: []*margitv1.Ref{
			{Name: []byte("refs/heads/main"), Oid: "1111111111111111111111111111111111111111"},
			{Name: []byte("refs/heads/z\xe9"), Oid: "2222222222222222222222222222222222222222"},
		},
		Packs: []*margitv1.Pack{{
			Data:  &margitv1.ObjectRef{Key: "repos/r/packs/a.pack", Size: 10, Sha384: []byte{1}},
			Index: &margitv1.ObjectRef{Key: "repos/r/packs/a.idx", Size: 5, Sha384: []byte{2}},
		}},
		Entries: []*margitv1.ObjectRef{{Key: "repos/r/wal/3-a", Size: 9, Sha384: []byte{3}}},
	}
}

// unknownField is field 99, which no Manifest or Entry version defines.
func unknownField() []byte {
	b := protowire.AppendTag(nil, 99, protowire.BytesType)
	return protowire.AppendBytes(b, []byte("from a newer release"))
}

func TestRoundTrip(t *testing.T) {
	m := valid()
	b, err := manifest.Encode(m)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	got, err := manifest.Decode(b)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if !proto.Equal(got, m) {
		t.Fatalf("Decode(Encode(m)) = %v, want %v", got, m)
	}
}

func TestSchemaVersion(t *testing.T) {
	for _, v := range []uint32{0, manifest.SchemaVersion + 1} {
		m := valid()
		m.SchemaVersion = v
		if _, err := manifest.Encode(m); !errors.Is(err, manifest.ErrSchemaVersion) {
			t.Errorf("Encode with version %d: got %v, want ErrSchemaVersion", v, err)
		}
		b, err := proto.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := manifest.Decode(b); !errors.Is(err, manifest.ErrSchemaVersion) {
			t.Errorf("Decode with version %d: got %v, want ErrSchemaVersion", v, err)
		}
	}
}

func TestRefs(t *testing.T) {
	tests := map[string][]string{
		"unsorted":  {"refs/heads/b", "refs/heads/a"},
		"duplicate": {"refs/heads/a", "refs/heads/a"},
	}
	for name, refs := range tests {
		t.Run(name, func(t *testing.T) {
			m := valid()
			m.Refs = nil
			for _, r := range refs {
				m.Refs = append(m.Refs, &margitv1.Ref{Name: []byte(r), Oid: "1"})
			}
			if _, err := manifest.Encode(m); !errors.Is(err, manifest.ErrRefs) {
				t.Errorf("Encode: got %v, want ErrRefs", err)
			}
			b, err := proto.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := manifest.Decode(b); !errors.Is(err, manifest.ErrRefs) {
				t.Errorf("Decode: got %v, want ErrRefs", err)
			}
		})
	}
}

func TestDefaultBranch(t *testing.T) {
	for _, branch := range []string{"", "main", "refs/tags/v1", "refs/heads/", "refs/heads/a..b", "refs/heads/HEAD"} {
		t.Run(branch, func(t *testing.T) {
			m := valid()
			m.DefaultBranch = []byte(branch)
			if _, err := manifest.Encode(m); !errors.Is(err, manifest.ErrDefaultBranch) {
				t.Errorf("Encode: got %v, want ErrDefaultBranch", err)
			}
			b, err := proto.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := manifest.Decode(b); !errors.Is(err, manifest.ErrDefaultBranch) {
				t.Errorf("Decode: got %v, want ErrDefaultBranch", err)
			}
		})
	}
}

func TestUnknownFieldKept(t *testing.T) {
	b, err := manifest.Encode(valid())
	if err != nil {
		t.Fatal(err)
	}
	b = append(b, unknownField()...)

	m, err := manifest.Decode(b)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	m.Seq++
	out, err := manifest.Encode(m)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if !bytes.Contains(out, unknownField()) {
		t.Fatal("unknown field lost on rewrite")
	}
}

func TestDecodeGarbage(t *testing.T) {
	if _, err := manifest.Decode([]byte{0xff}); err == nil {
		t.Fatal("Decode of garbage succeeded")
	}
}

func FuzzDecode(f *testing.F) {
	b, err := manifest.Encode(valid())
	if err != nil {
		f.Fatal(err)
	}
	f.Add(b)
	f.Add(append(b, unknownField()...))
	f.Fuzz(func(t *testing.T, b []byte) {
		m, err := manifest.Decode(b)
		if err != nil {
			return
		}
		out, err := manifest.Encode(m)
		if err != nil {
			t.Fatalf("Encode of a decoded manifest: %v", err)
		}
		m2, err := manifest.Decode(out)
		if err != nil {
			t.Fatalf("Decode of a re-encoded manifest: %v", err)
		}
		if !proto.Equal(m, m2) {
			t.Fatalf("re-encoded manifest differs: %v, want %v", m2, m)
		}
	})
}
