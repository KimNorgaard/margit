package cache_test

import (
	"bytes"
	"context"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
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

const repoID = "01JF8ZQ3V5X6Y7Z8A9B0C1D2E3"

// git runs git in dir with the host's configuration switched off.
func git(t *testing.T, dir string, stdin io.Reader, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(context.WithoutCancel(t.Context()), "git", args...)
	cmd.Dir = dir
	cmd.Stdin = stdin
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, stderr.String())
	}
	return strings.TrimSpace(out.String())
}

// env is a repository in the fake store, a git working repository that
// produces its commits and packs, and a cache.
type env struct {
	t    *testing.T
	s    *fake.Store
	w    *wal.Writer
	snap manifest.Snapshot
	src  string
	dir  string
	c    *cache.Cache
	n    int
}

func newEnv(t *testing.T) *env {
	t.Helper()
	s := fake.New(nil)
	w := wal.NewWriter(s, wal.NewGuard(s, signingtest.Verifier(t, fake.New(time.Now))), signingtest.Signer(), time.Now)
	snap, err := w.Create(t.Context(), wal.Actor{}, repoID, "org", "repo", []byte("refs/heads/main"))
	if err != nil {
		t.Fatal(err)
	}
	src := t.TempDir()
	git(t, src, nil, "init", "-q", "-b", "main")
	dir := t.TempDir()
	return &env{t: t, s: s, w: w, snap: snap, src: src, dir: dir, c: cache.New(dir, s, wal.NewGuard(s, signingtest.Verifier(t, fake.New(time.Now))), cache.Options{})}
}

func (e *env) commit() string {
	e.t.Helper()
	e.n++
	name := fmt.Sprintf("f%d", e.n)
	if err := os.WriteFile(filepath.Join(e.src, name), []byte(name), 0o600); err != nil {
		e.t.Fatal(err)
	}
	git(e.t, e.src, nil, "add", name)
	git(e.t, e.src, nil, "commit", "-q", "-m", name)
	return git(e.t, e.src, nil, "rev-parse", "HEAD")
}

// pack returns the pack and index of the objects reachable from revs, such as
// "<new>" and "^<old>".
func (e *env) pack(revs ...string) (data, index []byte) {
	e.t.Helper()
	tmp := e.t.TempDir()
	base := filepath.Join(tmp, "p")
	git(e.t, e.src, strings.NewReader(strings.Join(revs, "\n")+"\n"), "pack-objects", "-q", "--revs", base)
	packs, err := filepath.Glob(base + "-*.pack")
	if err != nil || len(packs) != 1 {
		e.t.Fatalf("pack-objects wrote %v: %v", packs, err)
	}
	data, err = os.ReadFile(packs[0])
	if err != nil {
		e.t.Fatal(err)
	}
	index, err = os.ReadFile(strings.TrimSuffix(packs[0], ".pack") + ".idx")
	if err != nil {
		e.t.Fatal(err)
	}
	return data, index
}

// push moves ref from old to next through the WAL, with a pack of revs.
func (e *env) push(ref, old, next string, revs ...string) {
	e.t.Helper()
	data, index := e.pack(revs...)
	snap, err := e.w.Push(e.t.Context(), wal.Actor{}, repoID, e.snap,
		[]*margitv1.RefUpdate{{Ref: []byte(ref), OldOid: old, NewOid: next}},
		&wal.Pack{Data: bytes.NewReader(data), Index: bytes.NewReader(index)}, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	e.snap = snap
}

// rewrite stores m as the repository's manifest at the same seq, as
// compaction does.
func (e *env) rewrite(change func(m *margitv1.Manifest)) {
	e.t.Helper()
	m := e.snap.Manifest
	m.WriterToken = []byte(ulid.New(time.Now()))
	change(m)
	b, err := manifest.Encode(repoID, m)
	if err != nil {
		e.t.Fatal(err)
	}
	v, err := e.s.Put(e.t.Context(), manifest.Key(repoID), bytes.NewReader(b), int64(len(b)), objectstore.IfMatch(e.snap.Version))
	if err != nil {
		e.t.Fatal(err)
	}
	e.snap = manifest.Snapshot{Manifest: m, Version: v}
}

// put uploads data under key and returns its descriptor.
func (e *env) put(key string, data []byte) *margitv1.ObjectRef {
	e.t.Helper()
	if _, err := e.s.Put(e.t.Context(), key, bytes.NewReader(data), int64(len(data)), objectstore.CreateOnly()); err != nil {
		e.t.Fatal(err)
	}
	h := sha512.Sum384(data)
	return &margitv1.ObjectRef{Key: key, Size: uint64(len(data)), Sha384: h[:]}
}

func (e *env) gitDir() string { return filepath.Join(e.dir, repoID+".git") }

// read runs Read at the current manifest and returns the snapshot fn saw.
func (e *env) read() manifest.Snapshot {
	e.t.Helper()
	return e.readAt(e.current())
}

// current reads the repository's manifest from the store.
func (e *env) current() manifest.Snapshot {
	e.t.Helper()
	snap, err := manifest.Read(e.t.Context(), e.s, repoID)
	if err != nil {
		e.t.Fatal(err)
	}
	return snap
}

// readAt runs Read with target and returns the snapshot fn saw.
func (e *env) readAt(target manifest.Snapshot) manifest.Snapshot {
	e.t.Helper()
	var got manifest.Snapshot
	if err := e.c.Read(e.t.Context(), repoID, target, func(_ context.Context, _ string, s manifest.Snapshot) error {
		got = s
		return nil
	}); err != nil {
		e.t.Fatal(err)
	}
	return got
}

// files lists the paths under the cached repository.
func (e *env) files() []string {
	e.t.Helper()
	var out []string
	err := filepath.WalkDir(e.gitDir(), func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			rel, _ := filepath.Rel(e.gitDir(), p)
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return out
}

func (e *env) packFiles() []string {
	var out []string
	for _, f := range e.files() {
		if strings.HasPrefix(f, "objects/pack/") {
			out = append(out, strings.TrimPrefix(f, "objects/pack/"))
		}
	}
	return out
}

func TestReadServesManifest(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit()
	e.push("refs/heads/main", "", c1, c1)

	err := e.c.Read(t.Context(), repoID, e.current(), func(_ context.Context, gitDir string, s manifest.Snapshot) error {
		if s.Version != e.snap.Version {
			t.Errorf("fn got version %q, want %q", s.Version, e.snap.Version)
		}
		if got := git(t, gitDir, nil, "--git-dir=.", "rev-parse", "refs/heads/main"); got != c1 {
			t.Errorf("main = %s, want %s", got, c1)
		}
		if got := git(t, gitDir, nil, "--git-dir=.", "symbolic-ref", "HEAD"); got != "refs/heads/main" {
			t.Errorf("HEAD = %s", got)
		}
		git(t, gitDir, nil, "--git-dir=.", "fsck", "--full", "--strict")
		out := filepath.Join(t.TempDir(), "out")
		git(t, e.src, nil, "clone", "-q", "--no-local", gitDir, out)
		if got := git(t, out, nil, "rev-parse", "HEAD"); got != c1 {
			t.Errorf("clone HEAD = %s, want %s", got, c1)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	name := "pack-" + strings.TrimSuffix(filepath.Base(e.snap.Manifest.GetPacks()[0].GetData().GetKey()), ".pack")
	if got := e.packFiles(); len(got) != 2 || got[0] != name+".idx" || got[1] != name+".pack" {
		t.Fatalf("pack files %v, want %s.{idx,pack}", got, name)
	}
}

// An alternates file would let git serve objects from outside the
// repository, so reconcile removes one.
func TestReconcileRemovesAlternates(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit()
	e.push("refs/heads/main", "", c1, c1)
	foreign := git(t, e.src, strings.NewReader("foreign"), "hash-object", "-w", "--stdin")
	hasForeign := func(gitDir string) bool {
		cmd := exec.CommandContext(t.Context(), "git", "--git-dir=.", "cat-file", "-e", foreign)
		cmd.Dir = gitDir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		return cmd.Run() == nil
	}

	err := e.c.Write(t.Context(), repoID, func(gitDir string, _ manifest.Snapshot) error {
		p := filepath.Join(gitDir, "objects", "info", "alternates")
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			return err
		}
		if err := os.WriteFile(p, []byte(filepath.Join(e.src, ".git", "objects")+"\n"), 0o600); err != nil {
			return err
		}
		if !hasForeign(gitDir) {
			return errors.New("the planted alternates file doesn't reach the foreign object")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	e.read()
	if _, err := os.Stat(filepath.Join(e.gitDir(), "objects", "info")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("objects/info survived reconcile: %v", err)
	}
	if hasForeign(e.gitDir()) {
		t.Fatal("the cached repository still reads the foreign object")
	}
}

func TestReconcileReplacesFiles(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit()
	e.push("refs/heads/main", "", c1, c1)

	// What receive-pack leaves, or a killed one.
	err := e.c.Write(t.Context(), repoID, func(gitDir string, _ manifest.Snapshot) error {
		for name, data := range map[string]string{
			"refs/heads/loose":          c1 + "\n",
			"packed-refs.lock":          "",
			"objects/incoming-x/pack/p": "x",
			"objects/ab/cdef":           "x",
			"objects/pack/tmp_pack_x":   "x",
			"objects/pack/pack-a.pack":  "x",
			"description":               "x",
			"shallow":                   c1 + "\n",
		} {
			p := filepath.Join(gitDir, name)
			if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
				return err
			}
			if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	c2 := e.commit()
	e.push("refs/heads/main", c1, c2, c2, "^"+c1)
	e.read()
	want := []string{"HEAD", "config", "packed-refs"}
	got := e.files()
	if len(got) != len(want)+4 {
		t.Fatalf("files %v, want %v and two pack pairs", got, want)
	}
	for _, f := range got {
		if !strings.HasPrefix(f, "objects/pack/pack-") && f != "HEAD" && f != "config" && f != "packed-refs" {
			t.Fatalf("stray file %s left in %v", f, got)
		}
	}
	if got := git(t, e.gitDir(), nil, "--git-dir=.", "for-each-ref", "--format=%(refname) %(objectname)"); got != "refs/heads/main "+c2 {
		t.Fatalf("refs = %q", got)
	}
	git(t, e.gitDir(), nil, "--git-dir=.", "fsck", "--full", "--strict")

	// Compaction: one pack replaces both, at the same seq.
	data, index := e.pack(c2)
	u := ulid.New(time.Now())
	pack := &margitv1.Pack{
		Data:  e.put("repos/"+repoID+"/packs/"+u+".pack", data),
		Index: e.put("repos/"+repoID+"/packs/"+u+".idx", index),
	}
	e.rewrite(func(m *margitv1.Manifest) { m.Packs = []*margitv1.Pack{pack} })
	if got := e.read(); got.Version != e.snap.Version {
		t.Fatalf("read version %q, want the compacted %q", got.Version, e.snap.Version)
	}
	if got := e.packFiles(); len(got) != 2 || got[0] != "pack-"+u+".idx" {
		t.Fatalf("pack files %v, want only pack-%s", got, u)
	}
	git(t, e.gitDir(), nil, "--git-dir=.", "fsck", "--full", "--strict")
}

func TestDefaultBranchChange(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit()
	e.push("refs/heads/dev", "", c1, c1)
	e.read()
	snap, err := e.w.SetDefaultBranch(t.Context(), wal.Actor{}, repoID, e.snap, []byte("refs/heads/dev"))
	if err != nil {
		t.Fatal(err)
	}
	e.snap = snap
	e.read()
	if got := git(t, e.gitDir(), nil, "--git-dir=.", "symbolic-ref", "HEAD"); got != "refs/heads/dev" {
		t.Fatalf("HEAD = %s, want refs/heads/dev", got)
	}
}

func TestDownloadFailures(t *testing.T) {
	for name, f := range map[string]fake.Fault{
		"truncated": fake.Truncate(10),
		"corrupt":   fake.Corrupt(),
		"error":     fake.Fail(objectstore.ErrUnknownOutcome),
	} {
		for _, key := range []string{"repos/*/packs/*.pack", "repos/*/packs/*.idx"} {
			t.Run(name+" "+key, func(t *testing.T) {
				e := newEnv(t)
				c1 := e.commit()
				e.push("refs/heads/main", "", c1, c1)
				e.s.Add(fake.Rule{Op: fake.OpGet, Key: key, Times: 1, Fault: f})

				ran := false
				err := e.c.Read(t.Context(), repoID, e.current(), func(context.Context, string, manifest.Snapshot) error {
					ran = true
					return nil
				})
				if err == nil || ran {
					t.Fatalf("Read = %v, fn ran = %v, want an error before fn", err, ran)
				}
				if name != "error" && !errors.Is(err, cache.ErrCorrupt) {
					t.Fatalf("Read = %v, want ErrCorrupt", err)
				}
				for _, f := range e.packFiles() {
					if strings.HasSuffix(f, ".idx") {
						t.Fatalf("index %s on disk after a failed download", f)
					}
					if !strings.HasSuffix(f, ".pack") {
						t.Fatalf("temporary file %s left on disk", f)
					}
					if name != "error" && strings.HasSuffix(key, ".pack") {
						t.Fatalf("corrupt pack %s on disk", f)
					}
				}
				e.read()
				git(t, e.gitDir(), nil, "--git-dir=.", "fsck", "--full")
			})
		}
	}
}

func TestPackKeyRefused(t *testing.T) {
	u, other := ulid.New(time.Now()), ulid.New(time.Now())
	prefix := "repos/" + repoID + "/packs/"
	for name, keys := range map[string][2]string{
		"other repository": {"repos/" + other + "/packs/" + u + ".pack", "repos/" + other + "/packs/" + u + ".idx"},
		"no prefix":        {u + ".pack", prefix + u + ".idx"},
		"dot dot":          {prefix + "../" + u + ".pack", prefix + "../" + u + ".idx"},
		"not a ULID":       {prefix + "x.pack", prefix + "x.idx"},
		"subdirectory":     {prefix + "a/" + u + ".pack", prefix + "a/" + u + ".idx"},
		"index mismatch":   {prefix + u + ".pack", prefix + other + ".idx"},
		"index suffix":     {prefix + u + ".pack", prefix + u + ".pack"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.rewrite(func(m *margitv1.Manifest) {
				m.Packs = []*margitv1.Pack{{
					Data:  &margitv1.ObjectRef{Key: keys[0], Size: 1, Sha384: []byte{1}},
					Index: &margitv1.ObjectRef{Key: keys[1], Size: 1, Sha384: []byte{1}},
				}}
			})
			err := e.c.Read(t.Context(), repoID, e.current(), func(context.Context, string, manifest.Snapshot) error { return nil })
			if !errors.Is(err, cache.ErrPackKey) {
				t.Fatalf("Read = %v, want ErrPackKey", err)
			}
		})
	}
}

// Sizes that overflow the cache's accounting would turn eviction off.
func TestPackSizeRefused(t *testing.T) {
	const most = 1 << 50
	for _, tc := range []struct {
		name    string
		sizes   [4]uint64 // data and index of two packs
		refused bool
	}{
		{"most", [4]uint64{most - 3, 1, 1, 1}, false},
		{"sum", [4]uint64{most - 3, 1, 1, 2}, true},
		{"data", [4]uint64{most + 1, 0, 0, 0}, true},
		{"index", [4]uint64{0, math.MaxInt64, 0, 0}, true},
		{"sum that wraps", [4]uint64{1 << 63, 0, 1 << 63, 0}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.rewrite(func(m *margitv1.Manifest) {
				m.Packs = nil
				for i := range 2 {
					key := "repos/" + repoID + "/packs/" + ulid.New(time.Now())
					m.Packs = append(m.Packs, &margitv1.Pack{
						Data:  &margitv1.ObjectRef{Key: key + ".pack", Size: tc.sizes[2*i], Sha384: []byte{1}},
						Index: &margitv1.ObjectRef{Key: key + ".idx", Size: tc.sizes[2*i+1], Sha384: []byte{1}},
					})
				}
			})
			err := e.c.Read(t.Context(), repoID, e.current(), func(context.Context, string, manifest.Snapshot) error { return nil })
			if err == nil || errors.Is(err, cache.ErrPackSize) != tc.refused {
				t.Errorf("Read = %v, want ErrPackSize %v", err, tc.refused)
			}
		})
	}
}

// A zero target would read as seq 0 and match any cached files.
func TestZeroTargetRefused(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit()
	e.push("refs/heads/main", "", c1, c1)
	e.read()
	err := e.c.Read(t.Context(), repoID, manifest.Snapshot{}, func(context.Context, string, manifest.Snapshot) error {
		t.Fatal("fn ran with a zero target")
		return nil
	})
	if !errors.Is(err, cache.ErrTarget) {
		t.Fatalf("Read = %v, want ErrTarget", err)
	}
}

func TestRepoIDRefused(t *testing.T) {
	e := newEnv(t)
	read := func(context.Context, string, manifest.Snapshot) error { return nil }
	write := func(string, manifest.Snapshot) error { return nil }
	for _, id := range []string{"", "../x", "a/b", strings.ToLower(repoID), repoID + ".git"} {
		if err := e.c.Read(t.Context(), id, e.snap, read); !errors.Is(err, cache.ErrRepoID) {
			t.Errorf("Read(%q) = %v, want ErrRepoID", id, err)
		}
		if err := e.c.Write(t.Context(), id, write); !errors.Is(err, cache.ErrRepoID) {
			t.Errorf("Write(%q) = %v, want ErrRepoID", id, err)
		}
	}
	if entries, _ := os.ReadDir(e.dir); len(entries) != 0 {
		t.Fatalf("cache directory holds %v", entries)
	}
}

// counter counts manifest reads, and calls after, when set, at the end of each
// that succeeds. The read then fails with the error of after.
type counter struct {
	objectstore.Getter
	reads atomic.Int64
	after func() error
}

func (g *counter) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	if key == manifest.Key(repoID) {
		g.reads.Add(1)
		if g.after != nil {
			obj, err := g.Getter.Get(ctx, key, v)
			if err != nil {
				return nil, err
			}
			if err := g.after(); err != nil {
				return nil, errors.Join(err, obj.Body.Close())
			}
			return obj, nil
		}
	}
	return g.Getter.Get(ctx, key, v)
}

func newCountingEnv(t *testing.T) (*env, *counter) {
	t.Helper()
	e := newEnv(t)
	g := &counter{Getter: e.s}
	e.c = cache.New(e.dir, g, wal.NewGuard(g, signingtest.Verifier(e.t, fake.New(time.Now))), cache.Options{})
	return e, g
}

func TestOldTargetKeepsNewerCache(t *testing.T) {
	e, g := newCountingEnv(t)
	c1 := e.commit()
	e.push("refs/heads/main", "", c1, c1)
	old := e.snap
	c2 := e.commit()
	e.push("refs/heads/main", c1, c2, c2, "^"+c1)
	e.read()

	// The cache is newer than the target, so it serves without a reconcile.
	g.reads.Store(0)
	if got := e.readAt(old); got.Version != e.snap.Version {
		t.Fatalf("Read saw seq %d, want %d", got.Manifest.GetSeq(), e.snap.Manifest.GetSeq())
	}
	if n := g.reads.Load(); n != 0 {
		t.Fatalf("Read made %d manifest reads, want 0", n)
	}
	if got := git(t, e.gitDir(), nil, "--git-dir=.", "rev-parse", "refs/heads/main"); got != c2 {
		t.Fatalf("main = %s, want %s", got, c2)
	}
}

func TestFailedReconcileForgets(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit()
	e.push("refs/heads/main", "", c1, c1)
	e.read()
	old := e.snap
	c2 := e.commit()
	e.push("refs/heads/main", c1, c2, c2, "^"+c1)
	packs := e.snap.Manifest.GetPacks()
	e.s.Add(fake.Rule{Op: fake.OpGet, Key: packs[len(packs)-1].GetData().GetKey(), Times: 2, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})

	fn := func(context.Context, string, manifest.Snapshot) error {
		t.Fatal("fn ran on a repository whose reconcile failed")
		return nil
	}
	if err := e.c.Read(t.Context(), repoID, e.snap, fn); err == nil {
		t.Fatal("Read succeeded with a failing pack download")
	}

	// The target is the manifest the files matched before the failure.
	if err := e.c.Read(t.Context(), repoID, old, fn); err == nil {
		t.Fatal("Read with the old manifest succeeded")
	}
	if got := e.read(); got.Version != e.snap.Version {
		t.Fatalf("Read saw seq %d, want %d", got.Manifest.GetSeq(), e.snap.Manifest.GetSeq())
	}
}

func TestReconcileAfterFailedDownloadAndCompaction(t *testing.T) {
	e := newChecked(t)
	key := e.snap.Manifest.GetPacks()[0].GetData().GetKey()
	e.s.Add(fake.Rule{Op: fake.OpGet, Key: key, Times: 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
	err := e.c.Write(t.Context(), repoID, func(string, manifest.Snapshot) error { return nil })
	if !errors.Is(err, objectstore.ErrUnknownOutcome) {
		t.Fatalf("Write = %v, want failed download", err)
	}

	e.compacted(0, e.c1)
	e.read()
	if got := e.packFiles(); len(got) != 2 {
		t.Fatalf("pack files %v, want only the replacement pair", got)
	}
	git(t, e.gitDir(), nil, "--git-dir=.", "fsck", "--full", "--strict")
}

// A reconcile that finds the disk full removes the packs downloaded since the
// last one that succeeded, and keeps older ones. After another error the packs
// stay, so the next try downloads only the rest.
func TestFullDiskRemovesDownloads(t *testing.T) {
	for _, tt := range []struct {
		name string
		errs []error // of one reconcile each
		want int     // pack files left
	}{
		{"full disk", []error{syscall.ENOSPC}, 2},
		{"full quota", []error{syscall.EDQUOT}, 2},
		{"other error", []error{objectstore.ErrUnknownOutcome}, 4},
		{"full disk after another error", []error{context.Canceled, syscall.ENOSPC}, 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			c1 := e.commit()
			e.push("refs/heads/main", "", c1, c1)
			e.read()
			before := e.packFiles()
			c2 := e.commit()
			e.push("refs/heads/main", c1, c2, c2, "^"+c1)
			c3 := e.commit()
			e.push("refs/heads/main", c2, c3, c3, "^"+c2)

			// The last of the four requests fails. A second try downloads
			// only the pack that failed, and its second request fails again.
			skip := 3
			for _, want := range tt.errs {
				e.s.Add(fake.Rule{Op: fake.OpGet, Key: "repos/*/packs/*", Skip: skip, Times: 1, Fault: fake.Fail(want)})
				err := e.c.Read(t.Context(), repoID, e.current(), func(context.Context, string, manifest.Snapshot) error { return nil })
				if !errors.Is(err, want) {
					t.Fatalf("Read = %v, want %v", err, want)
				}
				skip = 1
			}
			got := e.packFiles()
			if len(got) != tt.want {
				t.Fatalf("pack files = %v, want %d", got, tt.want)
			}
			for _, f := range before {
				if !slices.Contains(got, f) {
					t.Fatalf("pack files = %v, want %s from before kept", got, f)
				}
			}
			e.read()
			git(t, e.gitDir(), nil, "--git-dir=.", "fsck", "--full")
		})
	}
}

// A full disk removes the downloads even when the pack's other file failed first.
func TestFullDiskAfterOtherFailure(t *testing.T) {
	for _, full := range []string{".pack", ".idx"} {
		t.Run("full disk for "+full, func(t *testing.T) {
			e := newEnv(t)
			var failing atomic.Bool
			started := make(chan struct{})
			g := &bodyGetter{Getter: e.s, body: func(ctx context.Context, key string, b io.ReadCloser) io.ReadCloser {
				if !failing.Load() || !strings.Contains(key, "/packs/") {
					return b
				}
				read := func() error {
					select {
					case <-started:
						return objectstore.ErrUnknownOutcome
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				if strings.HasSuffix(key, full) {
					read = func() error {
						close(started)

						// The group cancels only after it recorded the other error.
						<-ctx.Done()
						return syscall.ENOSPC
					}
				}
				return &hookBody{ReadCloser: b, read: read, closed: func() {}}
			}}
			e.c = cache.New(e.dir, g, wal.NewGuard(g, signingtest.Verifier(t, fake.New(time.Now))), cache.Options{})
			c1 := e.commit()
			e.push("refs/heads/main", "", c1, c1)
			e.read()
			before := e.packFiles()
			c2 := e.commit()
			e.push("refs/heads/main", c1, c2, c2, "^"+c1)
			c3 := e.commit()
			e.push("refs/heads/main", c2, c3, c3, "^"+c2)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			read := func() error {
				return e.c.Read(ctx, repoID, e.current(), func(context.Context, string, manifest.Snapshot) error { return nil })
			}

			// The first try leaves one new pack on disk, so that the second has
			// a download to remove.
			e.s.Add(fake.Rule{Op: fake.OpGet, Key: "repos/*/packs/*", Skip: 3, Times: 1, Fault: fake.Fail(objectstore.ErrNotFound)})
			if err := read(); !errors.Is(err, objectstore.ErrNotFound) {
				t.Fatalf("Read = %v, want ErrNotFound", err)
			}
			if got := e.packFiles(); len(got) != 4 {
				t.Fatalf("pack files = %v, want 4", got)
			}
			failing.Store(true)
			if err := read(); !errors.Is(err, syscall.ENOSPC) || !errors.Is(err, objectstore.ErrUnknownOutcome) {
				t.Fatalf("Read = %v, want ENOSPC and ErrUnknownOutcome", err)
			}
			if got := e.packFiles(); !slices.Equal(got, before) {
				t.Fatalf("pack files = %v, want %v", got, before)
			}
		})
	}
}

// Compaction rewrites the manifest at the same seq. A Read that read the
// version before it must still end.
func TestSameSeqNewVersionEndsRead(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit()
	e.push("refs/heads/main", "", c1, c1)
	e.read()
	old := e.snap
	e.rewrite(func(*margitv1.Manifest) {})
	if got := e.read(); got.Version != e.snap.Version {
		t.Fatalf("Read saw version %q, want the rewritten %q", got.Version, e.snap.Version)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var got manifest.Snapshot
	if err := e.c.Read(ctx, repoID, old, func(_ context.Context, _ string, s manifest.Snapshot) error {
		got = s
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got.Version != e.snap.Version {
		t.Fatalf("Read saw version %q, want %q", got.Version, e.snap.Version)
	}
}

// Reads that queue behind a Write all miss the forgotten snapshot, and each
// checks the cache again before it reads the manifest. See
// docs/adr/0123-queued-cache-reads.md.
func TestQueuedReadsShareReconcile(t *testing.T) {
	const readers = 8
	for _, tt := range []struct {
		name string

		// queued runs once every reader waits. push commits to main and raises
		// the high-water seq.
		queued func(e *env, g *counter, push func() error)
		want   int64
	}{
		{"current target", func(*env, *counter, func() error) {}, 1},

		// The version at the target's seq can be older or newer than the target.
		{"target from before a compaction", func(e *env, _ *counter, _ func() error) {
			e.rewrite(func(*margitv1.Manifest) {})
		}, readers},

		// The pod commits after the first reconcile read the manifest, so that
		// snapshot matches every target but is below the high-water seq.
		{"high-water seq rises during the wait", func(_ *env, g *counter, push func() error) {
			g.after = sync.OnceValue(push)
		}, 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e, g := newCountingEnv(t)
			guard := wal.NewGuard(g, signingtest.Verifier(t, fake.New(time.Now)))
			e.c = cache.New(e.dir, g, guard, cache.Options{})
			c1 := e.commit()
			e.push("refs/heads/main", "", c1, c1)
			target := e.current()

			// A reader runs push under the exclusive lock, where a t.Fatal
			// would strand the other readers, so push returns its error.
			c2 := e.commit()
			data, index := e.pack(c2, "^"+c1)
			push := func() error {
				snap, err := e.w.Push(e.t.Context(), wal.Actor{}, repoID, e.snap,
					[]*margitv1.RefUpdate{{Ref: []byte("refs/heads/main"), OldOid: c1, NewOid: c2}},
					&wal.Pack{Data: bytes.NewReader(data), Index: bytes.NewReader(index)}, nil)
				if err != nil {
					return err
				}
				e.snap = snap
				guard.Committed(repoID, snap.Manifest.GetSeq())
				return nil
			}

			synctest.Test(t, func(t *testing.T) {
				var wg sync.WaitGroup
				if err := e.c.Write(t.Context(), repoID, func(string, manifest.Snapshot) error {
					for range readers {
						wg.Go(func() {
							if err := e.c.Read(t.Context(), repoID, target, func(_ context.Context, _ string, s manifest.Snapshot) error {
								if s.Version != e.snap.Version {
									t.Errorf("Read saw version %q, want %q", s.Version, e.snap.Version)
								}
								return nil
							}); err != nil {
								t.Error(err)
							}
						})
					}

					// Every reader now waits for the shared lock. The end of
					// the Write grants it to all of them at once.
					synctest.Wait()
					g.reads.Store(0)
					tt.queued(e, g, push)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				wg.Wait()
			})
			if n := g.reads.Load(); n != tt.want {
				t.Fatalf("%d queued reads made %d manifest reads, want %d", readers, n, tt.want)
			}
		})
	}
}

func TestWriteAfterWrite(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit()
	e.push("refs/heads/main", "", c1, c1)
	c2 := e.commit()
	if err := e.c.Write(t.Context(), repoID, func(string, manifest.Snapshot) error {
		e.push("refs/heads/main", c1, c2, c2, "^"+c1)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.c.Write(t.Context(), repoID, func(gitDir string, s manifest.Snapshot) error {
		if s.Version != e.snap.Version {
			t.Errorf("second Write saw seq %d, want %d", s.Manifest.GetSeq(), e.snap.Manifest.GetSeq())
		}
		if got := git(t, gitDir, nil, "--git-dir=.", "rev-parse", "refs/heads/main"); got != c2 {
			t.Errorf("main = %s, want %s", got, c2)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func packedRefs(m *margitv1.Manifest) string {
	var b strings.Builder
	b.WriteString("# pack-refs with: sorted \n")
	for _, r := range m.GetRefs() {
		fmt.Fprintf(&b, "%s %s\n", r.GetOid(), r.GetName())
	}
	return b.String()
}

// Readers and writers run while pushes land. Every fn must see files that
// match its snapshot.
func TestConcurrent(t *testing.T) {
	// A budget of one byte evicts the repository whenever no call pins it.
	for _, maxBytes := range []int64{0, 1} {
		t.Run(fmt.Sprint("budget ", maxBytes), func(t *testing.T) { runConcurrent(t, maxBytes) })
	}
}

func runConcurrent(t *testing.T, maxBytes int64) {
	t.Helper()
	e := newEnv(t)
	e.c = cache.New(e.dir, e.s, wal.NewGuard(e.s, signingtest.Verifier(e.t, fake.New(time.Now))), cache.Options{MaxBytes: maxBytes, OnCorrupt: func(_, file string) {
		t.Errorf("Check reported %s", file)
	}})
	c1 := e.commit()
	e.push("refs/heads/main", "", c1, c1)
	type push struct {
		old, next   string
		data, index []byte
	}
	pushes := make([]push, 0, 8)
	prev := c1
	for range 8 {
		c := e.commit()
		data, index := e.pack(c, "^"+prev)
		pushes = append(pushes, push{prev, c, data, index})
		prev = c
	}

	check := func(_ context.Context, gitDir string, s manifest.Snapshot) error {
		b, err := os.ReadFile(filepath.Join(gitDir, "packed-refs"))
		if err != nil {
			return err
		}
		if string(b) != packedRefs(s.Manifest) {
			return fmt.Errorf("packed-refs %q doesn't match seq %d", b, s.Manifest.GetSeq())
		}
		for _, p := range s.Manifest.GetPacks() {
			name := "pack-" + strings.TrimSuffix(filepath.Base(p.GetData().GetKey()), ".pack")
			for _, ext := range []string{".pack", ".idx"} {
				if _, err := os.Stat(filepath.Join(gitDir, "objects", "pack", name+ext)); err != nil {
					return err
				}
			}
		}
		return nil
	}

	var done atomic.Bool
	errs := make(chan error, 16)
	var wg sync.WaitGroup
	wg.Go(func() {
		defer done.Store(true)
		snap := e.snap
		for _, p := range pushes {
			var err error
			snap, err = e.w.Push(t.Context(), wal.Actor{}, repoID, snap,
				[]*margitv1.RefUpdate{{Ref: []byte("refs/heads/main"), OldOid: p.old, NewOid: p.next}},
				&wal.Pack{Data: bytes.NewReader(p.data), Index: bytes.NewReader(p.index)}, nil)
			if err != nil {
				errs <- err
				return
			}
		}
	})
	for range 4 {
		wg.Go(func() {
			for !done.Load() {
				target, err := manifest.Read(t.Context(), e.s, repoID)
				if err == nil {
					err = e.c.Read(t.Context(), repoID, target, check)
				}
				if err != nil {
					errs <- err
					return
				}
			}
		})
	}
	for range 2 {
		wg.Go(func() {
			for !done.Load() {
				err := e.c.Write(t.Context(), repoID, func(gitDir string, s manifest.Snapshot) error {
					if err := check(t.Context(), gitDir, s); err != nil {
						return err
					}
					return os.WriteFile(filepath.Join(gitDir, "packed-refs.lock"), nil, 0o600)
				})
				if err != nil {
					errs <- err
					return
				}
			}
		})
	}
	wg.Go(func() {
		for !done.Load() {
			checkPass(t, e.c, t.Context())
		}
	})
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}

	// Inside fn, because with a budget the repository is evicted after it.
	err := e.c.Read(t.Context(), repoID, e.current(), func(_ context.Context, gitDir string, _ manifest.Snapshot) error {
		if got := git(t, gitDir, nil, "--git-dir=.", "rev-parse", "refs/heads/main"); got != prev {
			return fmt.Errorf("main = %s, want %s", got, prev)
		}
		git(t, gitDir, nil, "--git-dir=.", "fsck", "--full", "--strict")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// A reconcile waits for the requests that still read the files, because it
// deletes packs that a compaction replaced.
func TestReconcileWaitsForRead(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit()
	e.push("refs/heads/main", "", c1, c1)
	err := e.c.Read(t.Context(), repoID, e.current(), func(_ context.Context, gitDir string, s manifest.Snapshot) error {
		c2 := e.commit()
		e.push("refs/heads/main", c1, c2, c2, "^"+c1)
		newer := e.current()
		reconciled := make(chan error, 1)
		t.Cleanup(func() {
			if err := <-reconciled; err != nil {
				t.Error(err)
			}
		})
		go func() {
			reconciled <- e.c.Read(context.WithoutCancel(t.Context()), repoID, newer, func(context.Context, string, manifest.Snapshot) error { return nil })
		}()

		// Nothing shows that the reconcile waits, so give it time to run.
		time.Sleep(200 * time.Millisecond)
		b, err := os.ReadFile(filepath.Join(gitDir, "packed-refs"))
		if err != nil {
			return err
		}
		if string(b) != packedRefs(s.Manifest) {
			return errors.New("the files changed during the read")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestClean(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "repos")
	if err := cache.Clean(dir); err != nil {
		t.Fatalf("Clean of a missing directory: %v", err)
	}
	for _, p := range []string{repoID + ".git/objects/x", "other.git/x", repoID + "/x", "notes.txt"} {
		if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(p)), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, p), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := cache.Clean(dir); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if strings.Join(names, " ") != repoID+" notes.txt other.git" {
		t.Fatalf("left %v, want everything but %s.git", names, repoID)
	}
}

// receive-pack can change the files without a new manifest, for example when
// pre-receive rejects the push after git wrote a lock file.
func TestWriteForgets(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit()
	e.push("refs/heads/main", "", c1, c1)
	if err := e.c.Write(t.Context(), repoID, func(gitDir string, _ manifest.Snapshot) error {
		return os.WriteFile(filepath.Join(gitDir, "refs", "loose"), []byte(c1+"\n"), 0o600)
	}); err != nil {
		t.Fatal(err)
	}
	e.read()
	if _, err := os.Stat(filepath.Join(e.gitDir(), "refs", "loose")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("loose ref after Read: %v", err)
	}
}

// A killed receive-pack leaves its quarantine, and no later request may come
// to remove it.
func TestWriteRemovesQuarantine(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit()
	e.push("refs/heads/main", "", c1, c1)
	killed := errors.New("killed")
	if err := e.c.Write(t.Context(), repoID, func(gitDir string, _ manifest.Snapshot) error {
		q := filepath.Join(gitDir, "objects", "tmp_objdir-incoming-x", "pack")
		if err := os.MkdirAll(q, 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(q, "tmp_pack_x"), []byte("x"), 0o600); err != nil {
			return err
		}
		return killed
	}); !errors.Is(err, killed) {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Join(e.gitDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "pack" {
		t.Errorf("objects holds %v after a killed push, want only pack", entries)
	}
	if len(e.packFiles()) != 2 {
		t.Errorf("pack files %q, want the two of the first push", e.packFiles())
	}
}

// TestFetch checks that Fetch writes a repository with only the packs it is
// given, refuses a bad key and a corrupt file, and that git can read it.
func TestFetch(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit()
	e.push("refs/heads/main", "", c1, c1)
	c2 := e.commit()
	e.push("refs/heads/main", c1, c2, c2, "^"+c1)
	packs := e.snap.Manifest.GetPacks()

	gitDir := filepath.Join(t.TempDir(), "r.git")
	if err := cache.Fetch(t.Context(), e.s, repoID, gitDir, packs[1:]); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	got, err := filepath.Glob(filepath.Join(gitDir, "objects", "pack", "*"))
	if err != nil || len(got) != 2 {
		t.Fatalf("pack files %v, %v, want the second pack's two", got, err)
	}
	git(t, gitDir, nil, "--git-dir=.", "cat-file", "-e", c2)
	if out, err := exec.CommandContext(t.Context(), "git", "--git-dir="+gitDir, "cat-file", "-e", c1).CombinedOutput(); err == nil {
		t.Fatalf("the first pack's commit is present: %s", out)
	}

	bad := &margitv1.Pack{Data: &margitv1.ObjectRef{Key: "repos/" + repoID + "/packs/x.pack"}, Index: &margitv1.ObjectRef{Key: "repos/" + repoID + "/packs/x.idx"}}
	if err := cache.Fetch(t.Context(), e.s, repoID, filepath.Join(t.TempDir(), "b.git"), []*margitv1.Pack{bad}); !errors.Is(err, cache.ErrPackKey) {
		t.Fatalf("Fetch = %v, want ErrPackKey", err)
	}
	e.s.Add(fake.Rule{Op: fake.OpGet, Key: "repos/*/packs/*.pack", Times: 1, Fault: fake.Corrupt()})
	if err := cache.Fetch(t.Context(), e.s, repoID, filepath.Join(t.TempDir(), "c.git"), packs[:1]); !errors.Is(err, cache.ErrCorrupt) {
		t.Fatalf("Fetch = %v, want ErrCorrupt", err)
	}
}

// bodyGetter passes each body that it gets through body.
type bodyGetter struct {
	objectstore.Getter

	body func(ctx context.Context, key string, b io.ReadCloser) io.ReadCloser
}

func (g *bodyGetter) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	o, err := g.Getter.Get(ctx, key, v)
	if err == nil {
		o.Body = g.body(ctx, key, o.Body)
	}
	return o, err
}

// hookBody calls read before each Read, and closed on Close.
type hookBody struct {
	io.ReadCloser

	read   func() error
	closed func()
}

func (b *hookBody) Read(p []byte) (int, error) {
	if err := b.read(); err != nil {
		return 0, err
	}
	return b.ReadCloser.Read(p)
}

func (b *hookBody) Close() error {
	b.closed()
	return b.ReadCloser.Close()
}

// The index downloads while the data does, and doesn't land before it. Without the
// overlap, the data waits forever and synctest reports a deadlock.
func TestPackDownloadsOverlap(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit()
	e.push("refs/heads/main", "", c1, c1)
	gitDir := filepath.Join(t.TempDir(), "r.git")
	pattern := filepath.Join(gitDir, "objects", "pack", "pack-*")
	synctest.Test(t, func(t *testing.T) {
		indexDone := make(chan struct{})
		var early []string
		g := &bodyGetter{Getter: e.s, body: func(_ context.Context, key string, b io.ReadCloser) io.ReadCloser {
			if strings.HasSuffix(key, ".idx") {
				return &hookBody{ReadCloser: b, read: func() error { return nil }, closed: func() { close(indexDone) }}
			}
			return &hookBody{ReadCloser: b, read: func() error {
				<-indexDone
				early, _ = filepath.Glob(pattern)
				return nil
			}, closed: func() {}}
		}}
		if err := cache.Fetch(t.Context(), g, repoID, gitDir, e.snap.Manifest.GetPacks()); err != nil {
			t.Fatal(err)
		}
		if len(early) != 0 {
			t.Errorf("%v on disk before the data was read", early)
		}
	})
	git(t, gitDir, nil, "--git-dir=.", "cat-file", "-e", c1)
}

// An index without its data would make git fail, so the index stays away when the
// data can't be renamed.
func TestIndexLandsAfterData(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit()
	e.push("refs/heads/main", "", c1, c1)
	packs := e.snap.Manifest.GetPacks()
	gitDir := filepath.Join(t.TempDir(), "r.git")
	data := "pack-" + filepath.Base(packs[0].GetData().GetKey())

	// A directory in its place makes the rename fail.
	if err := os.MkdirAll(filepath.Join(gitDir, "objects", "pack", data), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cache.Fetch(t.Context(), e.s, repoID, gitDir, packs); err == nil {
		t.Fatal("Fetch succeeded")
	}
	entries, err := os.ReadDir(filepath.Join(gitDir, "objects", "pack"))
	if err != nil || len(entries) != 1 {
		t.Errorf("pack directory holds %v, %v, want only %s", entries, err, data)
	}
}

// When one of a pack's downloads fails, the other is canceled and has ended by the
// time the call returns. The caller gets the failure, not the cancellation.
func TestPackDownloadCancelsOther(t *testing.T) {
	for _, ext := range []string{".pack", ".idx"} {
		t.Run("failed "+ext, func(t *testing.T) {
			e := newEnv(t)
			c1 := e.commit()
			e.push("refs/heads/main", "", c1, c1)
			gitDir := filepath.Join(t.TempDir(), "r.git")
			synctest.Test(t, func(t *testing.T) {
				started := make(chan struct{})
				var closed atomic.Bool
				g := &bodyGetter{Getter: e.s, body: func(ctx context.Context, key string, b io.ReadCloser) io.ReadCloser {
					if strings.HasSuffix(key, ext) {
						return &hookBody{ReadCloser: b, read: func() error {
							<-started
							return syscall.ENOSPC
						}, closed: func() {}}
					}
					return &hookBody{ReadCloser: b, read: func() error {
						close(started)
						<-ctx.Done()

						// A call that doesn't wait returns during the sleep.
						time.Sleep(time.Second)
						return ctx.Err()
					}, closed: func() { closed.Store(true) }}
				}}
				err := cache.Fetch(t.Context(), g, repoID, gitDir, e.snap.Manifest.GetPacks())
				if !errors.Is(err, syscall.ENOSPC) || errors.Is(err, context.Canceled) {
					t.Errorf("Fetch = %v, want only ENOSPC", err)
				}
				if !closed.Load() {
					t.Error("Fetch returned before the other download ended")
				}
				if left, _ := filepath.Glob(filepath.Join(gitDir, "objects", "pack", "*")); len(left) != 0 {
					t.Errorf("%v left on disk", left)
				}
			})
		})
	}
}

// TestReadBelowHighWater checks that Read reconciles rather than serve a
// cached snapshot below the guard's high-water seq, such as after this pod
// committed a newer one.
func TestReadBelowHighWater(t *testing.T) {
	e := newEnv(t)
	g := wal.NewGuard(e.s, signingtest.Verifier(t, fake.New(time.Now)))
	e.c = cache.New(e.dir, e.s, g, cache.Options{})
	c1 := e.commit()
	e.push("refs/heads/main", "", c1, c1)
	old := e.read()
	c2 := e.commit()
	e.push("refs/heads/main", c1, c2, c2, "^"+c1)
	g.Committed(repoID, e.snap.Manifest.GetSeq())

	if got := e.readAt(old); got.Version != e.snap.Version {
		t.Fatalf("Read saw seq %d, want %d", got.Manifest.GetSeq(), e.snap.Manifest.GetSeq())
	}
	if got := git(t, e.gitDir(), nil, "--git-dir=.", "rev-parse", "refs/heads/main"); got != c2 {
		t.Fatalf("main = %s, want %s", got, c2)
	}
}

// TestReconcileRefusesForged checks that a manifest whose refs differ from
// the state its head entry signs is neither served nor written on.
func TestReconcileRefusesForged(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit()
	e.push("refs/heads/main", "", c1, c1)
	e.read()
	c2 := e.commit()
	e.rewrite(func(m *margitv1.Manifest) { m.Refs[0].Oid = c2 })

	err := e.c.Read(t.Context(), repoID, e.snap, func(context.Context, string, manifest.Snapshot) error {
		t.Error("Read served a forged manifest")
		return nil
	})
	if !errors.Is(err, wal.ErrStateRefused) {
		t.Fatalf("Read: got %v, want ErrStateRefused", err)
	}
	err = e.c.Write(t.Context(), repoID, func(string, manifest.Snapshot) error {
		t.Error("Write ran on a forged manifest")
		return nil
	})
	if !errors.Is(err, wal.ErrStateRefused) {
		t.Fatalf("Write: got %v, want ErrStateRefused", err)
	}
}

// A Read or Write whose context ends while another request holds the lock
// returns the context's error at once, so it frees its slot and its spool.
// See docs/adr/0065-cache-lock-waits.md.
func TestLockWaitEnds(t *testing.T) {
	e := newEnv(t)
	held, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- e.c.Write(t.Context(), repoID, func(string, manifest.Snapshot) error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	for name, call := range map[string]func(context.Context) error{
		"Read": func(ctx context.Context) error {
			return e.c.Read(ctx, repoID, e.current(), func(context.Context, string, manifest.Snapshot) error { return nil })
		},
		"Write": func(ctx context.Context) error {
			return e.c.Write(ctx, repoID, func(string, manifest.Snapshot) error { return nil })
		},
	} {
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		got := make(chan error, 1)
		go func() { got <- call(ctx) }()
		select {
		case err := <-got:
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("%s = %v, want DeadlineExceeded", name, err)
			}
		case <-time.After(time.Second):
			t.Errorf("%s still waits a second after its deadline", name)
		}
		cancel()
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// The context a Read callback gets carries a channel that closes once a Write
// waits for the repository's lock.
func TestWaitingInRead(t *testing.T) {
	e := newEnv(t)
	done := make(chan error, 1)
	err := e.c.Read(t.Context(), repoID, e.current(), func(ctx context.Context, _ string, _ manifest.Snapshot) error {
		waiting := cache.Waiting(ctx)
		if waiting == nil {
			return errors.New("no waiting channel")
		}
		go func() { done <- e.c.Write(t.Context(), repoID, func(string, manifest.Snapshot) error { return nil }) }()
		select {
		case <-waiting:
			return nil
		case <-time.After(10 * time.Second):
			return errors.New("the channel didn't close for a waiting Write")
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if cache.Waiting(t.Context()) != nil {
		t.Fatal("Waiting outside a Read returned a channel")
	}
}

// TestWriteMeta checks that git reads a manifest's refs and default branch from
// the files that WriteMeta puts next to fetched packs.
func TestWriteMeta(t *testing.T) {
	e := newEnv(t)
	c := e.commit()
	e.push("refs/heads/main", "", c, c)
	gitDir := filepath.Join(t.TempDir(), "r.git")
	if err := cache.Fetch(t.Context(), e.s, repoID, gitDir, e.snap.Manifest.GetPacks()); err != nil {
		t.Fatal(err)
	}
	if err := cache.WriteMeta(gitDir, e.snap.Manifest); err != nil {
		t.Fatal(err)
	}
	if got := git(t, gitDir, nil, "--git-dir=.", "rev-parse", "HEAD", "refs/heads/main"); strings.TrimSpace(got) != c+"\n"+c {
		t.Errorf("HEAD and main = %q, want %s", got, c)
	}
	if err := cache.WriteMeta(filepath.Join(gitDir, "config"), e.snap.Manifest); err == nil {
		t.Error("WriteMeta wrote below a file")
	}
}
