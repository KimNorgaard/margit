package cache_test

import (
	"context"
	"crypto/sha512"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// A failed reconcile to a compacted manifest has the same seq as the old one,
// so only forgetting the snapshot keeps a reader with the old target out.
func TestFailedSameSeqReconcileForgets(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit()
	e.push("refs/heads/main", "", c1, c1)
	e.read()
	old := e.current()
	data, index := e.pack(c1)
	p := "repos/" + repoID + "/packs/" + ulid.New(time.Now())
	pack := &margitv1.Pack{Data: e.put(p+".pack", data), Index: e.put(p+".idx", index)}
	e.rewrite(func(m *margitv1.Manifest) { m.Packs = []*margitv1.Pack{pack} })
	e.s.Add(fake.Rule{Op: fake.OpGet, Key: p + ".pack", Times: 2, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
	for _, target := range []manifest.Snapshot{e.current(), old} {
		if err := e.c.Read(t.Context(), repoID, target, func(context.Context, string, manifest.Snapshot) error {
			t.Errorf("served with pack files %q", e.packFiles())
			return nil
		}); err == nil {
			t.Error("Read succeeded")
		}
	}
}

// A reconcile that can't remove what doesn't belong serves nothing.
func TestReconcileFailsWhenPruneFails(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root deletes every file")
	}
	e := newChecked(t)
	if err := e.c.Write(t.Context(), repoID, func(gitDir string, _ manifest.Snapshot) error {
		return os.WriteFile(filepath.Join(gitDir, "refs", "loose"), []byte(e.c1+"\n"), 0o600)
	}); err != nil {
		t.Fatal(err)
	}
	refs := filepath.Join(e.gitDir(), "refs")
	if err := os.Chmod(refs, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(refs, 0o700) })
	if err := e.c.Read(t.Context(), repoID, e.current(), func(context.Context, string, manifest.Snapshot) error {
		t.Error("served with a loose ref that the manifest doesn't have")
		return nil
	}); err == nil {
		t.Error("Read succeeded")
	}
}

// A pack counts as present only with both files.
func TestReconcileReplacesHalfPack(t *testing.T) {
	for _, pattern := range []string{"objects/pack/*.pack", "objects/pack/*.idx"} {
		t.Run(pattern, func(t *testing.T) {
			e := newChecked(t)
			e.read()
			before := e.packFiles()
			if err := os.Remove(e.file(pattern)); err != nil {
				t.Fatal(err)
			}
			e.rewrite(func(*margitv1.Manifest) {})
			e.read()
			if got := e.packFiles(); !slices.Equal(got, before) {
				t.Errorf("pack files %q, want %q", got, before)
			}
		})
	}
}

// An object longer than its recorded size is corrupt, even when the part up
// to that size matches.
func TestLongerObjectRefused(t *testing.T) {
	e := newChecked(t)
	data, index := e.pack(e.c1)
	p := "repos/" + repoID + "/packs/" + ulid.New(time.Now())
	long := e.put(p+".pack", append(slices.Clone(data), 'x'))
	h := sha512.Sum384(data)
	long.Size, long.Sha384 = uint64(len(data)), h[:]
	pack := &margitv1.Pack{Data: long, Index: e.put(p+".idx", index)}
	e.rewrite(func(m *margitv1.Manifest) { m.Packs = []*margitv1.Pack{pack} })
	err := e.c.Read(t.Context(), repoID, e.current(), func(context.Context, string, manifest.Snapshot) error { return nil })
	if !errors.Is(err, cache.ErrCorrupt) {
		t.Errorf("Read = %v, want ErrCorrupt", err)
	}
}

// Check reads a large pack at 50 MiB per second, and to its last byte.
func TestCheckLargePack(t *testing.T) {
	f := newFleet(t)
	id := f.repo(5 << 20)
	var corrupt []string
	f.c = cache.New(f.dir, f.s, wal.NewGuard(f.s, signingtest.Verifier(t, fake.New(time.Now))), cache.Options{OnCorrupt: func(_, file string) {
		corrupt = append(corrupt, file)
	}})
	f.read(id)
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		checkPass(t, f.c, t.Context())
		if d := time.Since(start); d != 100*time.Millisecond {
			t.Errorf("Check of 5 MiB took %v, want 100ms", d)
		}
	})
	if len(corrupt) != 0 {
		t.Fatalf("reported %q before the damage", corrupt)
	}

	pack := f.packs(id)[0]
	b, err := os.ReadFile(pack)
	if err != nil {
		t.Fatal(err)
	}
	b[len(b)-1] ^= 1
	if err := os.WriteFile(pack, b, 0o600); err != nil {
		t.Fatal(err)
	}
	checkPass(t, f.c, t.Context())
	if len(corrupt) != 1 {
		t.Errorf("reported %q, want the pack with a damaged last byte", corrupt)
	}
}
