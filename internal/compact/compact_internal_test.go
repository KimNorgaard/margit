package compact

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// TestPackMissingObjects checks that pack refuses a new pack that lacks an
// object an old index names.
func TestPackMissingObjects(t *testing.T) {
	// As in repack, the repository is under the output directory, which is
	// the one directory the sandbox lets pack-objects write.
	out := t.TempDir()
	gitDir := filepath.Join(out, "repo.git")
	if out, err := exec.CommandContext(t.Context(), "git", "init", "-q", "--bare", gitDir).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}

	// An index of a blob whose pack isn't there, so pack-objects can't
	// include the blob.
	src := t.TempDir()
	cmd := exec.CommandContext(t.Context(), "sh", "-c", `git init -q . && printf x | git hash-object -w --stdin | git pack-objects -q p`)
	cmd.Dir = src
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("make pack: %v: %s", err, out)
	}
	idx, err := filepath.Glob(filepath.Join(src, "p-*.idx"))
	if err != nil || len(idx) != 1 {
		t.Fatalf("index: %v %v", idx, err)
	}
	b, err := os.ReadFile(idx[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "objects", "pack", "pack-x.idx"), b, 0o600); err != nil {
		t.Fatal(err)
	}

	if _, _, err := pack(t.Context(), gitexectest.Runner(), gitDir, out, 1); !errors.Is(err, ErrMissingObjects) {
		t.Fatalf("pack = %v, want ErrMissingObjects", err)
	}
}

// TestPackBadHash checks that pack refuses a pack-objects hash that would make
// a path outside its output directory.
func TestPackBadHash(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\necho ../../x\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	gitDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(gitDir, "objects", "pack"), 0o700); err != nil {
		t.Fatal(err)
	}
	_, _, err := pack(t.Context(), gitexectest.PassThrough(t), gitDir, t.TempDir(), 0)
	if err == nil || !strings.Contains(err.Error(), "hash") {
		t.Fatalf("pack = %v, want a hash error", err)
	}
}

// A pack-objects that prints more than a hash fails pack, and nothing holds
// what it printed.
func TestPackOutputCap(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\nhead -c 100000 /dev/zero\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	gitDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(gitDir, "objects", "pack"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, _, err := pack(t.Context(), gitexectest.PassThrough(t), gitDir, t.TempDir(), 0); err == nil || strings.Contains(err.Error(), "hash") {
		t.Fatalf("pack = %v, want a git failure", err)
	}
}

// TestPackDamagedIndex checks that pack refuses a downloaded index that the
// disk damaged. git would copy the object under the wrong ID into the new pack.
func TestPackDamagedIndex(t *testing.T) {
	gitDir := filepath.Join(t.TempDir(), "r.git")
	cmd := exec.CommandContext(t.Context(), "sh", "-c", `git init -q --bare "$0" && cd "$0" && printf x | git hash-object -w --stdin | git pack-objects -q objects/pack/pack`, gitDir)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("make pack: %v: %s", err, out)
	}
	idx, err := filepath.Glob(filepath.Join(gitDir, "objects", "pack", "*.idx"))
	if err != nil || len(idx) != 1 {
		t.Fatalf("index: %v %v", idx, err)
	}
	b, err := os.ReadFile(idx[0])
	if err != nil {
		t.Fatal(err)
	}

	// The last byte of the only object ID, after the header and the fan-out.
	b[8+256*4+19] ^= 1
	if err := os.Remove(idx[0]); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(idx[0], b, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := pack(t.Context(), gitexectest.PassThrough(t), gitDir, t.TempDir(), 1); !errors.Is(err, wal.ErrDamagedPack) {
		t.Fatalf("pack = %v, want ErrDamagedPack", err)
	}
}

// TestPackMissingIndex checks that pack refuses to run when an old index is
// missing, because it couldn't tell which objects the new pack must hold.
func TestPackMissingIndex(t *testing.T) {
	out := t.TempDir()
	gitDir := filepath.Join(out, "repo.git")
	if err := os.MkdirAll(filepath.Join(gitDir, "objects", "pack"), 0o700); err != nil {
		t.Fatal(err)
	}
	_, _, err := pack(t.Context(), gitexectest.Runner(), gitDir, out, 2)
	if err == nil || !strings.Contains(err.Error(), "0 pack indexes") {
		t.Fatalf("pack = %v, want an error about the indexes", err)
	}
}

// TestApplyKeepsReview checks that a plan keeps the version, review state, ref
// policy and seq of the manifest it is applied to, which after a lost CAS is newer
// than the one it was built on. TestCompactKeepsReview does the same with stored
// manifests.
func TestApplyKeepsReview(t *testing.T) {
	const prefix = "repos/01JF8ZQ3V5X6Y7Z8A9B0C1D2E3/"
	ref := func(key string) *margitv1.ObjectRef {
		return &margitv1.ObjectRef{Key: prefix + key, Size: 8, Sha384: bytes.Repeat([]byte{5}, 48)}
	}
	pack := func(id string) *margitv1.Pack {
		return &margitv1.Pack{Data: ref("packs/" + id + ".pack"), Index: ref("packs/" + id + ".idx")}
	}
	entries := []*margitv1.ObjectRef{ref("wal/1"), ref("wal/2"), ref("wal/3"), ref("wal/4")}
	a, b, pushed, merged := pack("a"), pack("b"), pack("pushed"), pack("merged")

	for name, tc := range map[string]struct {
		plan    plan
		folded  int
		packs   []*margitv1.Pack // after the plan, without the push's
		through uint64           // of the base at seq 3
		newer   uint64           // through_seq after the push at seq 4
	}{
		"fold, complete":   {plan{folded: entries[:2]}, 2, []*margitv1.Pack{a, b}, 3, 4},
		"fold, gap":        {plan{folded: entries[:2]}, 2, []*margitv1.Pack{a, b}, 1, 1},
		"repack, complete": {plan{pack: merged, replaced: []*margitv1.Pack{a, b}}, 0, nil, 3, 4},
		"repack, gap":      {plan{pack: merged, replaced: []*margitv1.Pack{a, b}}, 0, nil, 1, 1},
	} {
		for _, version := range []uint32{manifest.ReviewSchemaVersion, manifest.RefPolicySchemaVersion} {
			t.Run(fmt.Sprintf("%s/version %d", name, version), func(t *testing.T) {
				base := &margitv1.Manifest{
					SchemaVersion: version,
					WriterToken:   bytes.Repeat([]byte{1}, 16),
					Seq:           3,
					Refs:          []*margitv1.Ref{{Name: []byte("refs/heads/main"), Oid: strings.Repeat("1", 40)}},
					Packs:         []*margitv1.Pack{a, b},
					Entries:       entries[:3],
					DefaultBranch: []byte("refs/heads/main"),
					Review: &margitv1.ReviewState{
						Marker:     "initial-01ARYZ6S41TSV4RRFFQ69G5FAV",
						ThroughSeq: tc.through,
						Root:       ref("review/01ARYZ6S41TSV4RRFFQ69G5FAW"),
					},
				}

				if version == manifest.RefPolicySchemaVersion {
					base.RefPolicy = &margitv1.RefPolicy{
						Revision: "01ARYZ6S41TSV4RRFFQ69G5FAV", Rules: []*margitv1.RefPolicyRule{{Ref: []byte("refs/heads/main")}},
					}
				}

				// The push that wins first. It leaves review alone after a gap.
				newer := proto.CloneOf(base)
				newer.WriterToken = bytes.Repeat([]byte{2}, 16)
				newer.Seq = 4
				newer.Refs[0].Oid = strings.Repeat("2", 40)
				newer.Packs = append(newer.Packs, pushed)
				newer.Entries = entries
				if tc.newer != tc.through {
					newer.Review.ThroughSeq = tc.newer
					newer.Review.Root = ref("review/01ARYZ6S41TSV4RRFFQ69G5FAX")
					newer.Review.Root.Size = 9
					newer.Review.Root.Sha384 = bytes.Repeat([]byte{6}, 48)
				}

				p := tc.plan
				p.ref = ref("checkpoints/c")
				var tokens [][]byte
				for _, m := range []*margitv1.Manifest{base, newer} {
					if err := manifest.CheckReview("01JF8ZQ3V5X6Y7Z8A9B0C1D2E3", m); err != nil {
						t.Fatalf("review state of the input: %v", err)
					}
					before := proto.CloneOf(m)
					got, err := p.apply(m)
					if err != nil {
						t.Fatalf("apply at seq %d: %v", m.GetSeq(), err)
					}
					if !proto.Equal(m, before) {
						t.Errorf("apply changed its input to %v, want %v", m, before)
					}

					token := got.GetWriterToken()
					if len(token) != 16 || bytes.Equal(token, before.GetWriterToken()) {
						t.Errorf("writer token = %x, want 16 new bytes", token)
					}
					tokens = append(tokens, token)

					// Everything else, review and seq included, is the input's.
					want := proto.CloneOf(before)
					want.WriterToken = token
					want.Checkpoint = p.ref
					want.Entries = want.GetEntries()[tc.folded:]
					want.Packs = append([]*margitv1.Pack{}, tc.packs...)
					if m == newer {
						want.Packs = append(want.Packs, pushed)
					}
					if p.pack != nil {
						want.Packs = append(want.Packs, p.pack)
					}
					if !proto.Equal(got, want) {
						t.Errorf("apply at seq %d = %v, want %v", m.GetSeq(), got, want)
					}
				}
				if bytes.Equal(tokens[0], tokens[1]) {
					t.Error("both applies gave the same writer token")
				}
			})
		}
	}
}
