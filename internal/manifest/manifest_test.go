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
		Entries:    []*margitv1.ObjectRef{{Key: "repos/r/wal/3-a", Size: 9, Sha384: []byte{3}}},
		Checkpoint: &margitv1.ObjectRef{Key: "repos/r/checkpoints/c", Size: 7, Sha384: []byte{4}},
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
	// Spec 4 section 2.1 fixes the version writers set at 1.
	if manifest.SchemaVersion != 1 {
		t.Fatalf("SchemaVersion = %d, want 1", manifest.SchemaVersion)
	}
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

const oid = "1111111111111111111111111111111111111111"

func refs(pairs ...string) []*margitv1.Ref {
	var out []*margitv1.Ref
	for i := 0; i < len(pairs); i += 2 {
		out = append(out, &margitv1.Ref{Name: []byte(pairs[i]), Oid: pairs[i+1]})
	}
	return out
}

func TestRefs(t *testing.T) {
	tests := map[string][]*margitv1.Ref{
		"unsorted":           refs("refs/heads/b", oid, "refs/heads/a", oid),
		"duplicate":          refs("refs/heads/a", oid, "refs/heads/a", oid),
		"not under refs":     refs("heads/a", oid),
		"HEAD":               refs("HEAD", oid),
		"newline":            refs("refs/heads/a\n2222222222222222222222222222222222222222 refs/heads/b", oid),
		"invalid name":       refs("refs/heads/a..b", oid),
		"short OID":          refs("refs/heads/a", oid[1:]),
		"uppercase OID":      refs("refs/heads/a", "ABCDEF1111111111111111111111111111111111"),
		"SHA-256 OID":        refs("refs/heads/a", oid+oid[:24]),
		"all-zero OID":       refs("refs/heads/a", "0000000000000000000000000000000000000000"),
		"empty OID":          refs("refs/heads/a", ""),
		"file and directory": refs("refs/heads/a", oid, "refs/heads/a/b", oid),
		"not adjacent":       refs("refs/heads/a", oid, "refs/heads/a-1", oid, "refs/heads/a/b", oid),
		"deeper directory":   refs("refs/heads/a", oid, "refs/heads/a/b/c", oid),
	}
	for name, rs := range tests {
		t.Run(name, func(t *testing.T) {
			m := valid()
			m.Refs = rs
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

func TestRefsAccepted(t *testing.T) {
	for _, rs := range [][]*margitv1.Ref{
		refs("refs/heads/a", oid, "refs/heads/ab", oid),
		refs("refs/heads/a-1", oid, "refs/heads/a/b", oid),
		refs("refs/heads/a/b", oid, "refs/tags/a", oid),
		refs("refs/x", "0123456789abcdef0123456789abcdef01234567"),
	} {
		m := valid()
		m.Refs = rs
		b, err := manifest.Encode(m)
		if err != nil {
			t.Fatalf("Encode(%v): %v", rs, err)
		}
		if _, err := manifest.Decode(b); err != nil {
			t.Fatalf("Decode(%v): %v", rs, err)
		}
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

func TestPublic(t *testing.T) {
	for v, want := range map[margitv1.Visibility]bool{
		margitv1.Visibility_VISIBILITY_UNSPECIFIED: false,
		margitv1.Visibility_VISIBILITY_PRIVATE:     false,
		margitv1.Visibility_VISIBILITY_PUBLIC:      true,
		3:                                          false,
		-1:                                         false,
	} {
		if got := manifest.Public(v); got != want {
			t.Errorf("Public(%d) = %v, want %v", v, got, want)
		}
	}
}

func TestCheckVisibility(t *testing.T) {
	for v, ok := range map[margitv1.Visibility]bool{
		margitv1.Visibility_VISIBILITY_UNSPECIFIED: false,
		margitv1.Visibility_VISIBILITY_PRIVATE:     true,
		margitv1.Visibility_VISIBILITY_PUBLIC:      true,
		3:                                          false,
		-1:                                         false,
	} {
		if err := manifest.CheckVisibility(v); (err == nil) != ok || (err != nil && !errors.Is(err, manifest.ErrVisibility)) {
			t.Errorf("CheckVisibility(%d) = %v, want ok %v", v, err, ok)
		}
	}
}

// A visibility a later release adds decodes, and reads as private.
func TestUnknownVisibility(t *testing.T) {
	m := valid()
	m.Visibility = 3
	b, err := manifest.Encode(m)
	if err != nil {
		t.Fatal(err)
	}
	got, err := manifest.Decode(b)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if got.GetVisibility() != 3 || manifest.Public(got.GetVisibility()) {
		t.Errorf("visibility %d, public %v", got.GetVisibility(), manifest.Public(got.GetVisibility()))
	}
}
