package manifest

import (
	"bytes"
	"crypto/sha512"
	"errors"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

const reviewRepo = "01JF0000000000000000000000"

func reviewed() *margitv1.Manifest {
	return &margitv1.Manifest{
		SchemaVersion: reviewVersion,
		WriterToken:   bytes.Repeat([]byte{7}, 16),
		DefaultBranch: []byte("refs/heads/main"),
		Seq:           3,
		Refs:          []*margitv1.Ref{{Name: []byte("refs/heads/main"), Oid: strings.Repeat("1", 40)}},
		Review: &margitv1.ReviewState{
			Marker:     "initial-01ARYZ6S41TSV4RRFFQ69G5FAV",
			ThroughSeq: 3,
			Root: &margitv1.ObjectRef{
				Key:    "repos/" + reviewRepo + "/review/01ARYZ6S41TSV4RRFFQ69G5FAW",
				Size:   8,
				Sha384: bytes.Repeat([]byte{5}, 48),
			},
		},
	}
}

// stored returns m as a bucket would hold it, with a checksum and without
// validation.
func stored(tb testing.TB, m *margitv1.Manifest) []byte {
	tb.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		tb.Fatal(err)
	}
	return withChecksum(b)
}

func withChecksum(b []byte) []byte {
	sum := sha512.Sum384(b)
	return slices.Concat(b, []byte{0x52, 0x30}, sum[:])
}

func unknownField() []byte {
	return protowire.AppendVarint(protowire.AppendTag(nil, 99, protowire.VarintType), 1)
}

func TestReviewRoundTrip(t *testing.T) {
	for name, edit := range map[string]func(m *margitv1.Manifest){
		"current":           func(*margitv1.Manifest) {},
		"stale through_seq": func(m *margitv1.Manifest) { m.Review.ThroughSeq = 1 },

		// Only review state refuses unknown fields. A rewrite keeps the others.
		"unknown manifest field": func(m *margitv1.Manifest) { m.ProtoReflect().SetUnknown(unknownField()) },
	} {
		m := reviewed()
		edit(m)
		b, err := encodeReview(reviewRepo, m)
		if err != nil {
			t.Fatalf("%s: encodeReview: %v", name, err)
		}
		n := len(b) - 50
		sum := sha512.Sum384(b[:n])
		if !bytes.Equal(b[n:], append([]byte{0x52, 0x30}, sum[:]...)) || Size(m) != len(b) {
			t.Errorf("%s: encodeReview = %x, want a trailing checksum and %d bytes", name, b, Size(m))
		}
		got, err := decodeReview(reviewRepo, b)
		if err != nil {
			t.Fatalf("%s: decodeReview: %v", name, err)
		}
		if !proto.Equal(got, m) || got.GetSchemaVersion() != 3 || got.GetSha384() != nil {
			t.Errorf("%s: decodeReview = %v, want %v", name, got, m)
		}
	}
}

// Review state of one repository is invalid in the manifest of another.
func TestReviewOtherRepo(t *testing.T) {
	const other = "01JF0000000000000000000009"
	if b, err := encodeReview(other, reviewed()); b != nil || !errors.Is(err, ErrCorrupt) {
		t.Errorf("encodeReview = %x, %v, want ErrCorrupt", b, err)
	}
	if m, err := decodeReview(other, stored(t, reviewed())); m != nil || !errors.Is(err, ErrCorrupt) {
		t.Errorf("decodeReview = %v, %v, want ErrCorrupt", m, err)
	}
}

// Production code must refuse the manifests that the private codec accepts.
func TestReviewNotEnabled(t *testing.T) {
	b, err := encodeReview(reviewRepo, reviewed())
	if err != nil {
		t.Fatal(err)
	}
	if m, err := Decode(b); m != nil || !errors.Is(err, ErrSchemaVersion) {
		t.Errorf("Decode = %v, %v, want ErrSchemaVersion", m, err)
	}
	if err := Validate(reviewed()); !errors.Is(err, ErrSchemaVersion) {
		t.Errorf("Validate = %v, want ErrSchemaVersion", err)
	}
	if b, err := Encode(reviewed()); b != nil || !errors.Is(err, ErrSchemaVersion) {
		t.Errorf("Encode = %x, %v, want ErrSchemaVersion", b, err)
	}
}

func TestReviewRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(m *margitv1.Manifest)
		want error
	}{
		"version 0":             {func(m *margitv1.Manifest) { m.SchemaVersion = 0 }, ErrSchemaVersion},
		"version 2 with review": {func(m *margitv1.Manifest) { m.SchemaVersion = 2 }, ErrSchemaVersion},
		"version 2":             {func(m *margitv1.Manifest) { m.SchemaVersion, m.Review = 2, nil }, ErrSchemaVersion},
		"version 4":             {func(m *margitv1.Manifest) { m.SchemaVersion = 4 }, ErrSchemaVersion},
		"ref policy":            {func(m *margitv1.Manifest) { m.RefPolicy = protected().GetRefPolicy() }, ErrCorrupt},
		"unsorted refs":         {func(m *margitv1.Manifest) { m.Refs = append(m.Refs, m.GetRefs()...) }, ErrRefs},
		"default branch":        {func(m *margitv1.Manifest) { m.DefaultBranch = nil }, ErrDefaultBranch},
	} {
		m := reviewed()
		tc.edit(m)
		checkRefused(t, name, m, tc.want)
	}

	// Version 1 has no checksum, so stored makes it corrupt before the version
	// counts.
	m := reviewed()
	m.SchemaVersion = 1
	b := stored(t, m)
	if _, err := decodeReview(reviewRepo, b); !errors.Is(err, ErrCorrupt) {
		t.Errorf("version 1 with a checksum: decodeReview = %v, want ErrCorrupt", err)
	}
	if _, err := decodeReview(reviewRepo, b[:len(b)-50]); !errors.Is(err, ErrSchemaVersion) {
		t.Errorf("version 1: decodeReview = %v, want ErrSchemaVersion", err)
	}
	if _, err := encodeReview(reviewRepo, m); !errors.Is(err, ErrSchemaVersion) {
		t.Errorf("version 1: encodeReview = %v, want ErrSchemaVersion", err)
	}
}

func checkRefused(t *testing.T, name string, m *margitv1.Manifest, want error) {
	t.Helper()
	before := proto.CloneOf(m)
	if b, err := encodeReview(reviewRepo, m); b != nil || !errors.Is(err, want) {
		t.Errorf("%s: encodeReview = %x, %v, want %v", name, b, err, want)
	}
	if !proto.Equal(m, before) {
		t.Errorf("%s: encodeReview changed the manifest to %v", name, m)
	}
	if got, err := decodeReview(reviewRepo, stored(t, m)); got != nil || !errors.Is(err, want) {
		t.Errorf("%s: decodeReview = %v, %v, want %v", name, got, err, want)
	}
}

func TestCheckReview(t *testing.T) {
	// It ignores the rest of the manifest, including the schema version.
	if err := CheckReview(reviewRepo, &margitv1.Manifest{Seq: 3, Review: reviewed().GetReview()}); err != nil {
		t.Errorf("valid review state: %v", err)
	}

	const badKey = "root: object key isn't a review node of the repository"
	for name, tc := range map[string]struct {
		edit func(m *margitv1.Manifest)
		want string
	}{
		"missing":               {func(m *margitv1.Manifest) { m.Review = nil }, "missing"},
		"empty":                 {func(m *margitv1.Manifest) { m.Review = &margitv1.ReviewState{} }, "marker isn't initial-<ulid>"},
		"unknown field":         {func(m *margitv1.Manifest) { m.GetReview().ProtoReflect().SetUnknown(unknownField()) }, "unknown field"},
		"unknown field in root": {func(m *margitv1.Manifest) { m.GetReview().GetRoot().ProtoReflect().SetUnknown(unknownField()) }, "unknown field"},
		"restored marker":       {func(m *margitv1.Manifest) { m.Review.Marker = "restored-01ARYZ6S41TSV4RRFFQ69G5FAV" }, "marker isn't initial-<ulid>"},
		"marker without a ULID": {func(m *margitv1.Manifest) { m.Review.Marker = "initial-" }, "marker isn't initial-<ulid>"},
		"zero through_seq":      {func(m *margitv1.Manifest) { m.Review.ThroughSeq = 0 }, "through_seq isn't 1 to the manifest's seq"},
		"future through_seq":    {func(m *margitv1.Manifest) { m.Review.ThroughSeq = 4 }, "through_seq isn't 1 to the manifest's seq"},
		"no root":               {func(m *margitv1.Manifest) { m.Review.Root = nil }, badKey},
		"root of another repo": {func(m *margitv1.Manifest) {
			m.Review.Root.Key = "repos/01JF0000000000000000000009/review/01ARYZ6S41TSV4RRFFQ69G5FAW"
		}, badKey},
		"root of 0 bytes":        {func(m *margitv1.Manifest) { m.Review.Root.Size = 0 }, "root: size isn't 1 to 16384 bytes"},
		"root with short digest": {func(m *margitv1.Manifest) { m.Review.Root.Sha384 = m.GetReview().GetRoot().GetSha384()[:47] }, "root: digest isn't 48 bytes"},
	} {
		m := reviewed()
		tc.edit(m)
		if err := CheckReview(reviewRepo, m); err == nil || err.Error() != tc.want {
			t.Errorf("%s: CheckReview = %v, want %q", name, err, tc.want)
		}
		checkRefused(t, name, m, ErrCorrupt)
	}
}

// No flipped bit gives a manifest that either decoder accepts.
func TestReviewFlippedBits(t *testing.T) {
	good, err := encodeReview(reviewRepo, reviewed())
	if err != nil {
		t.Fatal(err)
	}
	for i := range len(good) * 8 {
		b := bytes.Clone(good)
		b[i/8] ^= 1 << (i % 8)
		_, errReview := decodeReview(reviewRepo, b)
		_, errPlain := Decode(b)
		for name, err := range map[string]error{"decodeReview": errReview, "Decode": errPlain} {
			if !errors.Is(err, ErrCorrupt) && !errors.Is(err, ErrSchemaVersion) {
				t.Errorf("%s: byte %d bit %d: got %v, want ErrCorrupt or ErrSchemaVersion", name, i/8, i%8, err)
			}
		}
	}
	if _, err := decodeReview(reviewRepo, good[:len(good)-50]); !errors.Is(err, ErrCorrupt) {
		t.Errorf("no checksum: got %v, want ErrCorrupt", err)
	}
}

func FuzzDecodeReview(f *testing.F) {
	for _, edit := range []func(m *margitv1.Manifest){
		func(*margitv1.Manifest) {},
		func(m *margitv1.Manifest) { m.Review.ThroughSeq = 1 },
		func(m *margitv1.Manifest) { m.ProtoReflect().SetUnknown(unknownField()) },

		// The rest are invalid.
		func(m *margitv1.Manifest) { m.SchemaVersion = 1 },
		func(m *margitv1.Manifest) { m.SchemaVersion, m.Review = 2, nil },
		func(m *margitv1.Manifest) { m.SchemaVersion = 4 },
		func(m *margitv1.Manifest) { m.Review = nil },
		func(m *margitv1.Manifest) { m.GetReview().ProtoReflect().SetUnknown(unknownField()) },
		func(m *margitv1.Manifest) { m.Review.Marker = "initial-" },
		func(m *margitv1.Manifest) { m.Review.ThroughSeq = 4 },
		func(m *margitv1.Manifest) { m.Review.Root = nil },
		func(m *margitv1.Manifest) { m.Refs = append(m.Refs, m.GetRefs()...) },
		func(m *margitv1.Manifest) { m.DefaultBranch = nil },
	} {
		m := reviewed()
		edit(m)
		b := stored(f, m)
		f.Add(b)
		f.Add(b[:len(b)-checksumSize])
	}
	f.Add([]byte{0xff})
	f.Fuzz(func(t *testing.T, b []byte) {
		checkDecodeReview(t, b)

		// The fuzzer can't find a checksum, so this input has one. Without it,
		// few inputs would get to the validation.
		checkDecodeReview(t, withChecksum(b))
	})
}

func checkDecodeReview(t *testing.T, b []byte) {
	t.Helper()
	m, err := decodeReview(reviewRepo, b)
	if err != nil {
		known := errors.Is(err, ErrCorrupt) || errors.Is(err, ErrSchemaVersion) || errors.Is(err, ErrRefs) || errors.Is(err, ErrDefaultBranch)
		if m != nil || !known {
			t.Fatalf("decodeReview = %v, %v, want no manifest and a known error", m, err)
		}
		return
	}
	if _, err := Decode(b); !errors.Is(err, ErrSchemaVersion) {
		t.Fatalf("Decode of a version 3 manifest = %v, want ErrSchemaVersion", err)
	}
	out, err := encodeReview(reviewRepo, m)
	if err != nil {
		t.Fatalf("encodeReview of a decoded manifest: %v", err)
	}
	m2, err := decodeReview(reviewRepo, out)
	if err != nil {
		t.Fatalf("decodeReview of a re-encoded manifest: %v", err)
	}
	if !proto.Equal(m, m2) {
		t.Fatalf("re-encoded manifest differs: %v, want %v", m2, m)
	}
}
