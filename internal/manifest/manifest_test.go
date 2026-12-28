package manifest_test

import (
	"bytes"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"strings"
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

// encode encodes m with a checksum and without validating it.
func encode(t *testing.T, m *margitv1.Manifest) []byte {
	t.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return sum(b)
}

// sum appends the checksum field to b.
func sum(b []byte) []byte {
	h := sha512.Sum384(b)
	return append(append(bytes.Clone(b), 0x52, 0x30), h[:]...)
}

func TestRoundTrip(t *testing.T) {
	m := valid()
	b, err := manifest.Encode("r", m)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	got, err := manifest.Decode("r", b)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if !proto.Equal(got, m) {
		t.Fatalf("Decode(Encode(m)) = %v, want %v", got, m)
	}
}

func TestSchemaVersion(t *testing.T) {
	// Spec 4 section 3 fixes the versions.
	if manifest.SchemaVersion != 2 || manifest.ReviewSchemaVersion != 3 || manifest.RefPolicySchemaVersion != 4 || manifest.AutomaticSchemaVersion != 5 {
		t.Fatalf("versions %d, %d, %d and %d, want 2, 3, 4 and 5", manifest.SchemaVersion, manifest.ReviewSchemaVersion, manifest.RefPolicySchemaVersion, manifest.AutomaticSchemaVersion)
	}
	for _, v := range []uint32{0, 6} {
		m := valid()
		m.SchemaVersion = v
		if _, err := manifest.Encode("r", m); !errors.Is(err, manifest.ErrSchemaVersion) {
			t.Errorf("Encode with version %d: got %v, want ErrSchemaVersion", v, err)
		}
		b, err := proto.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := manifest.Decode("r", b); !errors.Is(err, manifest.ErrSchemaVersion) {
			t.Errorf("Decode with version %d: got %v, want ErrSchemaVersion", v, err)
		}
	}
}

// A version 1 or 2 manifest with review state is corrupt. Encode never drops the
// state and never raises the version to fit it, because no release that has this
// code may enable review.
func TestReview(t *testing.T) {
	full := &margitv1.ReviewState{
		Marker:     "initial-01JF0000000000000000000000",
		ThroughSeq: 3,
		Root:       &margitv1.ObjectRef{Key: "repos/r/review/a", Size: 8, Sha384: []byte{5}},
	}
	for name, review := range map[string]*margitv1.ReviewState{"full": full, "empty": {}} {
		for _, v := range []uint32{1, 2} {
			const what = "review state in schema version"
			m := valid()
			m.SchemaVersion, m.Review = v, review
			before := proto.CloneOf(m)
			if b, err := manifest.Encode("r", m); !errors.Is(err, manifest.ErrCorrupt) || !strings.Contains(err.Error(), what) || b != nil {
				t.Errorf("%s, version %d: Encode = %x, %v, want ErrCorrupt", name, v, b, err)
			}
			if !proto.Equal(m, before) {
				t.Errorf("%s, version %d: Encode changed the manifest to %v", name, v, m)
			}

			// Version 1 has no checksum, so only review can refuse it.
			b := encode(t, m)
			if v == 1 {
				b = b[:len(b)-50]
			}
			if _, err := manifest.Decode("r", b); !errors.Is(err, manifest.ErrCorrupt) || !strings.Contains(err.Error(), what) {
				t.Errorf("%s, version %d: Decode: got %v, want ErrCorrupt", name, v, err)
			}
		}
	}
}

// A ref policy needs schema version 4 or 5. Encode never drops the policy, stores it in
// an older version, which a pod without policy checks would accept, or raises the
// version to fit it. Versions 3 and 5 also need the review state that this manifest
// lacks. TestReviewRefused and TestVersion5RoundTrip have it.
func TestRefPolicy(t *testing.T) {
	for name, p := range map[string]*margitv1.RefPolicy{"full": policy(rule("refs/heads/main", 1)), "no rules": policy(), "empty": {}} {
		for v, want := range map[uint32]error{1: manifest.ErrCorrupt, 2: manifest.ErrCorrupt, 3: manifest.ErrCorrupt, 5: manifest.ErrCorrupt, 6: manifest.ErrSchemaVersion} {
			m := valid()
			m.SchemaVersion, m.RefPolicy = v, p
			before := proto.CloneOf(m)
			if b, err := manifest.Encode("r", m); !errors.Is(err, want) || b != nil {
				t.Errorf("%s, version %d: Encode = %x, %v, want %v", name, v, b, err, want)
			}
			if !proto.Equal(m, before) {
				t.Errorf("%s, version %d: Encode changed the manifest to %v", name, v, m)
			}

			// Version 1 has no checksum, so only the policy can refuse it.
			b := encode(t, m)
			if v == 1 {
				b = b[:len(b)-50]
			}
			if _, err := manifest.Decode("r", b); !errors.Is(err, want) {
				t.Errorf("%s, version %d: Decode: got %v, want %v", name, v, err, want)
			}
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
			if _, err := manifest.Encode("r", m); !errors.Is(err, manifest.ErrRefs) {
				t.Errorf("Encode: got %v, want ErrRefs", err)
			}
			if _, err := manifest.Decode("r", encode(t, m)); !errors.Is(err, manifest.ErrRefs) {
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
		b, err := manifest.Encode("r", m)
		if err != nil {
			t.Fatalf("Encode(%v): %v", rs, err)
		}
		if _, err := manifest.Decode("r", b); err != nil {
			t.Fatalf("Decode(%v): %v", rs, err)
		}
	}
}

func TestDefaultBranch(t *testing.T) {
	for _, branch := range []string{"", "main", "refs/tags/v1", "refs/heads/", "refs/heads/a..b", "refs/heads/HEAD"} {
		t.Run(branch, func(t *testing.T) {
			m := valid()
			m.DefaultBranch = []byte(branch)
			if _, err := manifest.Encode("r", m); !errors.Is(err, manifest.ErrDefaultBranch) {
				t.Errorf("Encode: got %v, want ErrDefaultBranch", err)
			}
			if _, err := manifest.Decode("r", encode(t, m)); !errors.Is(err, manifest.ErrDefaultBranch) {
				t.Errorf("Decode: got %v, want ErrDefaultBranch", err)
			}
		})
	}
}

func TestUnknownFieldKept(t *testing.T) {
	b, err := proto.Marshal(valid())
	if err != nil {
		t.Fatal(err)
	}

	m, err := manifest.Decode("r", sum(append(b, unknownField()...)))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	m.Seq++
	out, err := manifest.Encode("r", m)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if !bytes.Contains(out, unknownField()) {
		t.Fatal("unknown field lost on rewrite")
	}
}

func TestDecodeGarbage(t *testing.T) {
	if _, err := manifest.Decode("r", []byte{0xff}); err == nil {
		t.Fatal("Decode of garbage succeeded")
	}
}

// TestEncodedBytes fixes the stored form of a manifest. The checksum is
// sha384 of the bytes before its tag, as sha384sum prints it.
func TestEncodedBytes(t *testing.T) {
	m := &margitv1.Manifest{SchemaVersion: manifest.SchemaVersion, WriterToken: []byte("token"), Seq: 1, DefaultBranch: []byte("refs/heads/main")}
	b, err := manifest.Encode("r", m)
	if err != nil {
		t.Fatal(err)
	}
	const want = "0802" + "1205746f6b656e" + "1801" + "3a0f726566732f68656164732f6d61696e" + "5230" +
		"4da9158bc3473f13106e64181ae811eddba4736a05265b729fa6aadaae84ea2539e5c9b557d370614eb0f6cfa8947dd6"
	if got := hex.EncodeToString(b); got != want {
		t.Fatalf("Encode = %s\nwant %s", got, want)
	}
	if manifest.Size(m) != len(b) {
		t.Errorf("Size = %d, want %d", manifest.Size(m), len(b))
	}
}

// TestFlippedBits flips each bit of a manifest. With seq 1 a flip can turn seq
// into a second schema_version.
func TestFlippedBits(t *testing.T) {
	for _, seq := range []uint64{1, 2, 3, 300} {
		m := valid()
		m.Seq = seq
		good, err := manifest.Encode("r", m)
		if err != nil {
			t.Fatal(err)
		}
		for i := range len(good) * 8 {
			b := bytes.Clone(good)
			b[i/8] ^= 1 << (i % 8)
			if _, err := manifest.Decode("r", b); !errors.Is(err, manifest.ErrCorrupt) && !errors.Is(err, manifest.ErrSchemaVersion) {
				t.Errorf("seq %d, byte %d bit %d: got %v, want ErrCorrupt or ErrSchemaVersion", seq, i/8, i%8, err)
			}
		}
	}
}

// TestBadChecksum checks the forms that a flipped bit doesn't give.
func TestBadChecksum(t *testing.T) {
	plain, err := proto.Marshal(valid())
	if err != nil {
		t.Fatal(err)
	}
	old := valid()
	old.SchemaVersion = 1

	// The checksum is the content of a 50-byte writer token.
	token, err := proto.Marshal(&margitv1.Manifest{SchemaVersion: manifest.SchemaVersion, DefaultBranch: []byte("refs/heads/main")})
	if err != nil {
		t.Fatal(err)
	}
	token = append(token, 0x12, 50)
	for name, b := range map[string][]byte{
		"no checksum":        plain,
		"truncated":          encode(t, valid())[:len(plain)+49],
		"only a version":     {0x08, 0x02},
		"bytes after it":     append(encode(t, valid()), unknownField()...),
		"checksum in an old": encode(t, old),
		"in another field":   sum(token),
	} {
		if _, err := manifest.Decode("r", b); !errors.Is(err, manifest.ErrCorrupt) {
			t.Errorf("%s: got %v, want ErrCorrupt", name, err)
		}
	}
}

// TestUnchecked checks that a manifest from before the checksum decodes, and
// that its next write adds one.
func TestUnchecked(t *testing.T) {
	old := valid()
	old.SchemaVersion = 1
	b, err := proto.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	m, err := manifest.Decode("r", b)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.Checked(m) {
		t.Error("a manifest without a checksum counts as checked")
	}
	if b, err = manifest.Encode("r", m); err != nil {
		t.Fatal(err)
	}
	if m, err = manifest.Decode("r", b); err != nil {
		t.Fatal(err)
	}
	if !manifest.Checked(m) || m.GetSchemaVersion() != manifest.SchemaVersion || m.GetSha384() != nil {
		t.Errorf("rewritten as version %d with checksum %x in the message", m.GetSchemaVersion(), m.GetSha384())
	}
}

func FuzzDecode(f *testing.F) {
	b, err := proto.Marshal(valid())
	if err != nil {
		f.Fatal(err)
	}
	old := valid()
	old.SchemaVersion = 1
	unchecked, err := proto.Marshal(old)
	if err != nil {
		f.Fatal(err)
	}
	f.Add(sum(b))
	f.Add(sum(append(b, unknownField()...)))
	f.Add(unchecked)
	f.Add(append(unchecked, unknownField()...))
	f.Fuzz(func(t *testing.T, b []byte) {
		m, err := manifest.Decode("r", b)
		if err != nil {
			return
		}
		out, err := manifest.Encode("r", m)
		if err != nil {
			t.Fatalf("Encode of a decoded manifest: %v", err)
		}
		m2, err := manifest.Decode("r", out)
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
	b, err := manifest.Encode("r", m)
	if err != nil {
		t.Fatal(err)
	}
	got, err := manifest.Decode("r", b)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if got.GetVisibility() != 3 || manifest.Public(got.GetVisibility()) {
		t.Errorf("visibility %d, public %v", got.GetVisibility(), manifest.Public(got.GetVisibility()))
	}
}
