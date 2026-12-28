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
		SchemaVersion: ReviewSchemaVersion,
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
		b, err := Encode(reviewRepo, m)
		if err != nil {
			t.Fatalf("%s: Encode: %v", name, err)
		}
		n := len(b) - 50
		sum := sha512.Sum384(b[:n])
		if !bytes.Equal(b[n:], append([]byte{0x52, 0x30}, sum[:]...)) || Size(m) != len(b) {
			t.Errorf("%s: Encode = %x, want a trailing checksum and %d bytes", name, b, Size(m))
		}
		got, err := Decode(reviewRepo, b)
		if err != nil {
			t.Fatalf("%s: Decode: %v", name, err)
		}
		if !proto.Equal(got, m) || got.GetSchemaVersion() != 3 || got.GetSha384() != nil {
			t.Errorf("%s: Decode = %v, want %v", name, got, m)
		}
		if !Checked(got) {
			t.Errorf("%s: a version 3 manifest doesn't count as checked", name)
		}
	}
}

// Review state of one repository is invalid in the manifest of another.
func TestReviewOtherRepo(t *testing.T) {
	const other = "01JF0000000000000000000009"
	if b, err := Encode(other, reviewed()); b != nil || !errors.Is(err, ErrCorrupt) {
		t.Errorf("Encode = %x, %v, want ErrCorrupt", b, err)
	}
	if m, err := Decode(other, stored(t, reviewed())); m != nil || !errors.Is(err, ErrCorrupt) {
		t.Errorf("Decode = %v, %v, want ErrCorrupt", m, err)
	}
}

func TestReviewRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(m *margitv1.Manifest)
		want error
	}{
		"version 0":             {func(m *margitv1.Manifest) { m.SchemaVersion = 0 }, ErrSchemaVersion},
		"version 2 with review": {func(m *margitv1.Manifest) { m.SchemaVersion = 2 }, ErrCorrupt},
		"version 4, no policy":  {func(m *margitv1.Manifest) { m.SchemaVersion = 4 }, ErrRefPolicy},
		"ref policy":            {func(m *margitv1.Manifest) { m.RefPolicy = protected().GetRefPolicy() }, ErrCorrupt},
		"unsorted refs":         {func(m *margitv1.Manifest) { m.Refs = append(m.Refs, m.GetRefs()...) }, ErrRefs},
		"default branch":        {func(m *margitv1.Manifest) { m.DefaultBranch = nil }, ErrDefaultBranch},
	} {
		m := reviewed()
		tc.edit(m)
		checkRefused(t, name, m, tc.want)
	}
}

func checkRefused(t *testing.T, name string, m *margitv1.Manifest, want error) {
	t.Helper()
	before := proto.CloneOf(m)
	if b, err := Encode(reviewRepo, m); b != nil || !errors.Is(err, want) {
		t.Errorf("%s: Encode = %x, %v, want %v", name, b, err, want)
	}
	if !proto.Equal(m, before) {
		t.Errorf("%s: Encode changed the manifest to %v", name, m)
	}
	if got, err := Decode(reviewRepo, stored(t, m)); got != nil || !errors.Is(err, want) {
		t.Errorf("%s: Decode = %v, %v, want %v", name, got, err, want)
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

// No flipped bit gives a manifest that Decode accepts, such as one of version 2.
func TestReviewFlippedBits(t *testing.T) {
	good, err := Encode(reviewRepo, reviewed())
	if err != nil {
		t.Fatal(err)
	}
	for i := range len(good) * 8 {
		b := bytes.Clone(good)
		b[i/8] ^= 1 << (i % 8)
		if _, err := Decode(reviewRepo, b); !errors.Is(err, ErrCorrupt) && !errors.Is(err, ErrSchemaVersion) {
			t.Errorf("byte %d bit %d: got %v, want ErrCorrupt or ErrSchemaVersion", i/8, i%8, err)
		}
	}
	if _, err := Decode(reviewRepo, good[:len(good)-50]); !errors.Is(err, ErrCorrupt) {
		t.Errorf("no checksum: got %v, want ErrCorrupt", err)
	}
}

func FuzzDecodeReview(f *testing.F) {
	for _, edit := range []func(m *margitv1.Manifest){
		func(*margitv1.Manifest) {},
		func(m *margitv1.Manifest) { m.Review.ThroughSeq = 1 },
		func(m *margitv1.Manifest) { m.ProtoReflect().SetUnknown(unknownField()) },

		func(m *margitv1.Manifest) { m.SchemaVersion, m.Review = 2, nil },
		func(m *margitv1.Manifest) { m.SchemaVersion = 5 },
		func(m *margitv1.Manifest) { m.SchemaVersion, m.RefPolicy = 5, protected().GetRefPolicy() },

		// The rest are invalid.
		func(m *margitv1.Manifest) { m.SchemaVersion = 1 },
		func(m *margitv1.Manifest) { m.SchemaVersion = 4 },
		func(m *margitv1.Manifest) { m.SchemaVersion, m.Review = 5, nil },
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
		checkDecode(t, b)

		// The fuzzer can't find a checksum, so this input has one. Without it,
		// few inputs would get to the validation.
		checkDecode(t, withChecksum(b))
	})
}

func checkDecode(t *testing.T, b []byte) {
	t.Helper()
	m, err := Decode(reviewRepo, b)
	if err != nil {
		known := errors.Is(err, ErrCorrupt) || errors.Is(err, ErrSchemaVersion) || errors.Is(err, ErrRefs) || errors.Is(err, ErrDefaultBranch)
		if m != nil || !known {
			t.Fatalf("Decode = %v, %v, want no manifest and a known error", m, err)
		}
		return
	}
	v, review, policy := m.GetSchemaVersion(), m.GetReview() != nil, m.GetRefPolicy() != nil
	needsReview, needsPolicy := v == ReviewSchemaVersion || v == AutomaticSchemaVersion, v == RefPolicySchemaVersion
	if needsReview && !review || needsPolicy && !policy || review && v < ReviewSchemaVersion || policy && v < RefPolicySchemaVersion {
		t.Fatalf("version %d with review state %v and ref policy %v", v, m.GetReview(), m.GetRefPolicy())
	}
	if policy {
		if err := CheckRefPolicy(m.GetRefPolicy()); err != nil {
			t.Fatalf("decoded an invalid policy: %v", err)
		}
	}
	out, err := Encode(reviewRepo, m)
	if err != nil {
		t.Fatalf("Encode of a decoded manifest: %v", err)
	}
	m2, err := Decode(reviewRepo, out)
	if err != nil {
		t.Fatalf("Decode of a re-encoded manifest: %v", err)
	}
	if !proto.Equal(m, m2) {
		t.Fatalf("re-encoded manifest differs: %v, want %v", m2, m)
	}
}
