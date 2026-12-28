package wal_test

import (
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// The vectors were computed outside Go from the byte layout in
// docs/adr/0089-review-index.md, with the prefix of
// docs/adr/0114-version-five-review-hash.md for the last two. Each pair differs
// only in through_seq.
const (
	reviewCurrent = "54437cb6b66dc57a80538b380e50fe781652d34ba530f4c71d21cef58f1d8a8d2cedc69f5172ae9b659b687db9099f5c"
	reviewStale   = "0e86adc0e96bfa81def773b757b50f3930b438101df4708303135a5d2ac83878ee955eff92319df20ae90c99758319e5"

	reviewV5Current = "6b80da577c71c73d504f72b36dd7eda689a90dbb2f08db932b9eafe918e8a4329e1a79bf448b4ac9feb7f7b41f791f24"
	reviewV5Stale   = "164d563e28276da466d3b1a02410d5e7b8bf5274b763302bc91de07f20c8f1c2ce026ecd06efd06426ce531dc878e7d9"

	reviewSeq = 0x0102030405060708
)

// reviewed returns a version 3 manifest whose review state hashes to reviewCurrent.
func reviewed() *margitv1.Manifest {
	digest := make([]byte, 48)
	for i := range digest {
		digest[i] = byte(i)
	}
	return &margitv1.Manifest{SchemaVersion: 3, Seq: reviewSeq, Review: &margitv1.ReviewState{
		Marker:     "initial-01ARYZ6S41TSV4RRFFQ69G5FAV",
		ThroughSeq: reviewSeq,
		Root:       &margitv1.ObjectRef{Key: "repos/" + repo + "/review/01ARYZ6S41TSV4RRFFQ69G5FAW", Size: 0x1234, Sha384: digest},
	}}
}

// reviewedAs returns the manifest of reviewed with another schema version.
func reviewedAs(version uint32) *margitv1.Manifest {
	m := reviewed()
	m.SchemaVersion = version
	return m
}

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestReviewHash(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(m *margitv1.Manifest)
		want string
	}{
		"current":           {func(*margitv1.Manifest) {}, reviewCurrent},
		"stale through_seq": {func(m *margitv1.Manifest) { m.Review.ThroughSeq = 1 }, reviewStale},
		"ignores the rest": {func(m *margitv1.Manifest) {
			m.Seq++
			m.DefaultBranch, m.WriterToken = mainBranch, []byte("token")
		}, reviewCurrent},
		"version 4": {func(m *margitv1.Manifest) { m.SchemaVersion = 4 }, reviewCurrent},
		"version 4, stale through_seq": {func(m *margitv1.Manifest) {
			m.SchemaVersion, m.Review.ThroughSeq = 4, 1
		}, reviewStale},
		"version 5": {func(m *margitv1.Manifest) { m.SchemaVersion = 5 }, reviewV5Current},
		"version 5, stale through_seq": {func(m *margitv1.Manifest) {
			m.SchemaVersion, m.Review.ThroughSeq = 5, 1
		}, reviewV5Stale},
	} {
		m := reviewed()
		tc.edit(m)
		got, err := wal.ReviewHash(repo, m)
		if err != nil || hex.EncodeToString(got) != tc.want {
			t.Errorf("%s: ReviewHash = %x, %v, want %s", name, got, err, tc.want)
		}
	}
}

// TestReviewHashInvalid also checks that no signed hash makes invalid review
// state pass the comparison.
func TestReviewHashInvalid(t *testing.T) {
	unknown := protowire.AppendVarint(protowire.AppendTag(nil, 99, protowire.VarintType), 1)
	for name, edit := range map[string]func(r *margitv1.ReviewState){
		"empty":                 func(r *margitv1.ReviewState) { proto.Reset(r) },
		"unknown field":         func(r *margitv1.ReviewState) { r.ProtoReflect().SetUnknown(unknown) },
		"unknown field in root": func(r *margitv1.ReviewState) { r.GetRoot().ProtoReflect().SetUnknown(unknown) },
		"no marker":             func(r *margitv1.ReviewState) { r.Marker = "" },
		"restored marker":       func(r *margitv1.ReviewState) { r.Marker = "restored-01ARYZ6S41TSV4RRFFQ69G5FAV" },
		"marker without a kind": func(r *margitv1.ReviewState) { r.Marker = "01ARYZ6S41TSV4RRFFQ69G5FAV" },
		"lowercase marker":      func(r *margitv1.ReviewState) { r.Marker = "initial-01aryz6s41tsv4rrffq69g5fav" },
		"longer marker":         func(r *margitv1.ReviewState) { r.Marker += "0" },
		"zero through_seq":      func(r *margitv1.ReviewState) { r.ThroughSeq = 0 },
		"future through_seq":    func(r *margitv1.ReviewState) { r.ThroughSeq++ },
		"no root":               func(r *margitv1.ReviewState) { r.Root = nil },
		"root of another repo": func(r *margitv1.ReviewState) {
			r.Root.Key = strings.Replace(r.GetRoot().GetKey(), repo, "01JF0000000000000000000009", 1)
		},
		"root outside review":    func(r *margitv1.ReviewState) { r.Root.Key = "repos/" + repo + "/packs/01ARYZ6S41TSV4RRFFQ69G5FAW" },
		"root with a longer key": func(r *margitv1.ReviewState) { r.Root.Key += "0" },
		"root of 0 bytes":        func(r *margitv1.ReviewState) { r.Root.Size = 0 },
		"root over 16 KiB":       func(r *margitv1.ReviewState) { r.Root.Size = 16385 },
		"root with short digest": func(r *margitv1.ReviewState) { r.Root.Sha384 = r.GetRoot().GetSha384()[:47] },
	} {
		m := reviewed()
		edit(m.GetReview())
		if got, err := wal.ReviewHash(repo, m); got != nil || !errors.Is(err, wal.ErrReviewState) {
			t.Errorf("%s: ReviewHash = %x, %v, want ErrReviewState", name, got, err)
		}
		e := &margitv1.Entry{ReviewSha384: unhex(t, reviewCurrent)}
		if err := wal.CheckReviewHash(repo, m, e); !errors.Is(err, wal.ErrReviewState) {
			t.Errorf("%s: CheckReviewHash = %v, want ErrReviewState", name, err)
		}
	}
	if got, err := wal.ReviewHash(repo, &margitv1.Manifest{Seq: 1}); got != nil || !errors.Is(err, wal.ErrReviewState) {
		t.Errorf("no review state: ReviewHash = %x, %v, want ErrReviewState", got, err)
	}
	if got, err := wal.ReviewHash(repo, &margitv1.Manifest{SchemaVersion: 5, Seq: 1}); got != nil || !errors.Is(err, wal.ErrReviewState) {
		t.Errorf("version 5 without review state: ReviewHash = %x, %v, want ErrReviewState", got, err)
	}
}

// A version that can't have review state has no review hash, and neither prefix
// makes one pass the comparison.
func TestReviewHashUnsupportedVersion(t *testing.T) {
	for _, version := range []uint32{0, 1, 2, 6, 1<<32 - 1} {
		m := reviewedAs(version)
		if got, err := wal.ReviewHash(repo, m); got != nil || !errors.Is(err, wal.ErrReviewState) {
			t.Errorf("version %d: ReviewHash = %x, %v, want ErrReviewState", version, got, err)
		}
		for _, signed := range []string{reviewCurrent, reviewV5Current} {
			if err := wal.CheckReviewHash(repo, m, &margitv1.Entry{ReviewSha384: unhex(t, signed)}); !errors.Is(err, wal.ErrReviewState) {
				t.Errorf("version %d: CheckReviewHash = %v, want ErrReviewState", version, err)
			}
		}
	}
}

func TestCheckReviewHash(t *testing.T) {
	none := &margitv1.Manifest{SchemaVersion: 2, Seq: reviewSeq}
	stale := reviewed()
	stale.Review.ThroughSeq = 1
	for name, tc := range map[string]struct {
		m      *margitv1.Manifest
		signed string
		want   string
	}{
		"none":             {none, "", ""},
		"match":            {reviewed(), reviewCurrent, ""},
		"stale match":      {stale, reviewStale, ""},
		"state removed":    {none, reviewCurrent, "signs review state, and the manifest has none"},
		"state added":      {reviewed(), "", "signs no review state, and the manifest has some"},
		"other state":      {reviewed(), reviewStale, "signs other review state"},
		"truncated hash":   {reviewed(), reviewCurrent[:94], "signs other review state"},
		"hash with a tail": {reviewed(), reviewCurrent + "00", "signs other review state"},

		"version 4":                  {reviewedAs(4), reviewCurrent, ""},
		"version 5":                  {reviewedAs(5), reviewV5Current, ""},
		"version 5 stored as 3":      {reviewedAs(3), reviewV5Current, "signs other review state"},
		"version 5 stored as 4":      {reviewedAs(4), reviewV5Current, "signs other review state"},
		"version 3 or 4 stored as 5": {reviewedAs(5), reviewCurrent, "signs other review state"},
		"version 5, unsigned":        {reviewedAs(5), "", "signs no review state, and the manifest has some"},
		"version 5, state removed":   {&margitv1.Manifest{SchemaVersion: 5}, reviewV5Current, "signs review state, and the manifest has none"},
		"version 0, no state":        {&margitv1.Manifest{SchemaVersion: 0}, "", "signs no review state, which manifest version 0 doesn't allow"},
		"version 1, no state":        {&margitv1.Manifest{SchemaVersion: 1}, "", ""},
		"version 2, no state":        {&margitv1.Manifest{SchemaVersion: 2}, "", ""},
		"version 3, no state":        {&margitv1.Manifest{SchemaVersion: 3}, "", "signs no review state, which manifest version 3 doesn't allow"},
		"version 4, no state":        {&margitv1.Manifest{SchemaVersion: 4}, "", ""},
		"version 5, no state":        {&margitv1.Manifest{SchemaVersion: 5}, "", "signs no review state, which manifest version 5 doesn't allow"},
		"version 6, no state":        {&margitv1.Manifest{SchemaVersion: 6}, "", "signs no review state, which manifest version 6 doesn't allow"},
	} {
		var got string
		if err := wal.CheckReviewHash(repo, tc.m, &margitv1.Entry{ReviewSha384: unhex(t, tc.signed)}); err != nil {
			got = err.Error()
		}
		if got != tc.want {
			t.Errorf("%s: CheckReviewHash = %q, want %q", name, got, tc.want)
		}
	}
}

func TestCheckReviewHashSubstitutedRoot(t *testing.T) {
	m := reviewed()
	m.Review.Root = &margitv1.ObjectRef{
		Key:    "repos/" + repo + "/review/01ARYZ6S41TSV4RRFFQ69G5FAX",
		Size:   0x1235,
		Sha384: make([]byte, 48),
	}

	// The substitute must be valid, or the check would refuse it for its
	// structure and not for the signed hash.
	if _, err := wal.ReviewHash(repo, m); err != nil {
		t.Fatalf("ReviewHash = %v, want a valid substitute", err)
	}

	const want = "signs other review state"
	err := wal.CheckReviewHash(repo, m, &margitv1.Entry{ReviewSha384: unhex(t, reviewCurrent)})
	if err == nil || err.Error() != want {
		t.Errorf("CheckReviewHash = %v, want %q", err, want)
	}
}
