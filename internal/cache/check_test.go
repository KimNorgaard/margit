package cache_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/wal"
)

// checked is an env whose cache reports changed files to corrupt.
type checked struct {
	*env
	corrupt []string
	c1      string
}

func newChecked(t *testing.T) *checked {
	t.Helper()
	e := &checked{env: newEnv(t)}
	e.c = cache.New(e.dir, e.s, wal.NewGuard(e.s, signingtest.Verifier(t, fake.New(time.Now))), cache.Options{OnCorrupt: func(id, file string) {
		if id != repoID {
			t.Errorf("OnCorrupt got repository %s", id)
		}
		e.corrupt = append(e.corrupt, file)
	}})
	e.c1 = e.commit()
	e.push("refs/heads/main", "", e.c1, e.c1)
	return e
}

// file returns the path of the one cached file that matches pattern.
func (e *checked) file(pattern string) string {
	e.t.Helper()
	m, err := filepath.Glob(filepath.Join(e.gitDir(), pattern))
	if err != nil || len(m) != 1 {
		e.t.Fatalf("%s matches %v, %v", pattern, m, err)
	}
	return m[0]
}

func flip(t *testing.T, path string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	b[len(b)/2] ^= 1
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCheckRepairs(t *testing.T) {
	change := map[string]func(t *testing.T, path string){
		"flipped": flip,
		"truncated": func(t *testing.T, path string) {
			t.Helper()
			if err := os.Truncate(path, 10); err != nil {
				t.Fatal(err)
			}
		},
		"longer": func(t *testing.T, path string) {
			t.Helper()
			b, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, append(b, 'x'), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"missing": func(t *testing.T, path string) {
			t.Helper()
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		},
		"unreadable": func(t *testing.T, path string) {
			t.Helper()
			if os.Getuid() == 0 {
				t.Skip("root reads every file")
			}
			if err := os.Chmod(path, 0); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, damage := range change {
		for _, pattern := range []string{"objects/pack/*.pack", "objects/pack/*.idx", "config", "packed-refs", "HEAD"} {
			t.Run(name+" "+pattern, func(t *testing.T) {
				e := newChecked(t)
				e.read()
				path := e.file(pattern)
				good, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				damage(t, path)

				checkPass(t, e.c, t.Context())
				rel, err := filepath.Rel(e.gitDir(), path)
				if err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(e.corrupt, []string{rel}) {
					t.Fatalf("reported %q, want %q once", e.corrupt, rel)
				}

				e.read()
				if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, good) {
					t.Fatalf("the next Read didn't repair %s: %v", rel, err)
				}
				git(t, e.gitDir(), nil, "--git-dir=.", "fsck", "--full", "--strict")
				checkPass(t, e.c, t.Context())
				if len(e.corrupt) != 1 {
					t.Fatalf("a repaired repository was reported: %q", e.corrupt)
				}
			})
		}
	}
}

func TestCheckLeavesCleanCache(t *testing.T) {
	e := newChecked(t)
	e.read()
	before := e.files()
	checkPass(t, e.c, t.Context())

	// A Read that downloads a pack fails.
	e.s.Add(fake.Rule{Op: fake.OpGet, Key: "repos/*/packs/*", Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
	e.read()
	if after := e.files(); !slices.Equal(after, before) || len(e.corrupt) > 0 {
		t.Fatalf("files %q became %q, reported %q", before, after, e.corrupt)
	}
}

// A push forgets the snapshot, so its packs must be checked without one, and
// the files receive-pack may have changed must not be.
func TestCheckAfterPush(t *testing.T) {
	e := newChecked(t)
	write := func() {
		err := e.c.Write(t.Context(), repoID, func(gitDir string, _ manifest.Snapshot) error {
			return os.WriteFile(filepath.Join(gitDir, "packed-refs"), []byte("changed by a push\n"), 0o600)
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	write()
	checkPass(t, e.c, t.Context())
	if len(e.corrupt) > 0 {
		t.Fatalf("reported %q after a push", e.corrupt)
	}

	pack := e.file("objects/pack/*.pack")
	flip(t, pack)
	checkPass(t, e.c, t.Context())
	if len(e.corrupt) != 1 || !strings.HasSuffix(e.corrupt[0], ".pack") {
		t.Fatalf("reported %q, want the pack", e.corrupt)
	}
	if _, err := os.Stat(pack); err == nil {
		t.Fatal("the changed pack is still on disk")
	}
	write()
	git(t, e.gitDir(), nil, "--git-dir=.", "verify-pack", pack)
}

// Evicted repositories have no files, which isn't a mismatch.
func TestCheckSkipsEvicted(t *testing.T) {
	f := newFleet(t)
	id := f.repo(1000)
	f.c = cache.New(f.dir, f.s, wal.NewGuard(f.s, signingtest.Verifier(t, fake.New(time.Now))), cache.Options{MaxBytes: 1, OnCorrupt: func(_, file string) {
		t.Errorf("reported %s of an evicted repository", file)
	}})
	f.read(id)
	f.want(nil, []string{id})
	checkPass(t, f.c, t.Context())
}

// hookContext calls hook on its nth Err. Check asks once per repository and
// before each chunk it hashes, so a test can act in the middle of a file.
type hookContext struct {
	context.Context //nolint:containedctx // It is a context.
	n               int
	hook            func()
}

func (c *hookContext) Err() error {
	if c.n--; c.n == 0 {
		c.hook()
	}
	return c.Context.Err()
}

// during runs hook after Check hashed the first chunk of id's pack, which has
// at least five, and returns how many more chunks it then went on to.
func during(t *testing.T, f *fleet, id string, hook func()) int {
	t.Helper()
	if n := len(f.packs(id)); n != 1 {
		t.Fatalf("%d packs, want 1", n)
	}
	ctx := &hookContext{Context: t.Context(), n: 3, hook: hook}
	checkPass(t, f.c, ctx)
	if ctx.n > 0 {
		t.Fatal("Check ended before the hook")
	}
	return -ctx.n
}

// packs returns the paths of id's cached packs.
func (f *fleet) packs(id string) []string {
	f.t.Helper()
	m, err := filepath.Glob(filepath.Join(f.gitDir(id), "objects/pack/*.pack"))
	if err != nil {
		f.t.Fatal(err)
	}
	return m
}

// A push to a repository commits while Check hashes a pack of it. It would
// wait forever if Check held the lock.
func TestCheckDoesNotBlockWrite(t *testing.T) {
	f := newFleet(t)
	id := f.repo(5 << 20)
	f.open(0, nil)
	f.read(id)
	during(t, f, id, func() {
		ok := make(chan error, 1)
		go func() {
			ok <- f.c.Write(t.Context(), id, func(string, manifest.Snapshot) error { return nil })
		}()
		select {
		case err := <-ok:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(10 * time.Second):
			t.Error("Write waits for Check")
		}
	})
}

// A changed pack that is evicted or replaced while Check hashes it is closed
// at the next chunk and not reported, and a new copy stays.
func TestCheckStopsAtReplacedPack(t *testing.T) {
	for _, replace := range []bool{false, true} {
		t.Run(map[bool]string{false: "evicted", true: "replaced"}[replace], func(t *testing.T) {
			f := newFleet(t)
			id, other := f.repo(5<<20), f.repo(1000)
			size := f.measure(id)[0]
			f.c = cache.New(f.dir, f.s, wal.NewGuard(f.s, signingtest.Verifier(t, fake.New(time.Now))), cache.Options{MaxBytes: size, OnCorrupt: func(_, file string) {
				t.Errorf("reported %s", file)
			}})
			f.read(id)
			pack := f.packs(id)[0]
			good, err := os.ReadFile(pack)
			if err != nil {
				t.Fatal(err)
			}
			flip(t, pack)
			more := during(t, f, id, func() {
				f.read(other)
				f.want([]string{other}, []string{id})
				if replace {
					f.read(id)
				}
			})

			// The index of a replaced pack is one chunk.
			if more > 1 {
				t.Errorf("Check went on for %d chunks", more)
			}
			if !replace {
				f.want(nil, []string{id})
			} else if got, err := os.ReadFile(pack); err != nil || !bytes.Equal(got, good) {
				t.Errorf("the new pack is gone: %v", err)
			}
		})
	}
}

// When Check can't delete a changed pack, the next Read fails instead of
// serving it, and works once the files can be deleted.
func TestCheckUndeletablePack(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root deletes every file")
	}
	e := newChecked(t)
	e.read()
	idx := e.file("objects/pack/*.idx")
	flip(t, idx)
	dir := filepath.Dir(idx)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	checkPass(t, e.c, t.Context())
	if len(e.corrupt) != 1 {
		t.Fatalf("reported %q, want the index", e.corrupt)
	}
	err := e.c.Read(t.Context(), repoID, e.current(), func(context.Context, string, manifest.Snapshot) error {
		t.Error("Read served a pack that failed the check")
		return nil
	})
	if err == nil {
		t.Error("Read succeeded")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	e.read()
	git(t, e.gitDir(), nil, "--git-dir=.", "fsck", "--full", "--strict")
}

// A canceled check deletes and reports nothing, even in a changed pack.
func TestCheckCanceled(t *testing.T) {
	f := newFleet(t)
	id := f.repo(5 << 20)
	f.c = cache.New(f.dir, f.s, wal.NewGuard(f.s, signingtest.Verifier(t, fake.New(time.Now))), cache.Options{OnCorrupt: func(_, file string) {
		t.Errorf("reported %s", file)
	}})
	f.read(id)
	pack := f.packs(id)[0]
	flip(t, pack)
	ctx, cancel := context.WithCancel(t.Context())
	checkPass(t, f.c, &hookContext{Context: ctx, n: 3, hook: cancel})
	if ctx.Err() == nil {
		t.Fatal("Check ended before the cancel")
	}
	if _, err := os.Stat(pack); err != nil {
		t.Fatal(err)
	}
}

// checkPass runs one pass and reports its error, which no test here expects.
func checkPass(t *testing.T, c *cache.Cache, ctx context.Context) {
	t.Helper()
	if err := c.Check(ctx); err != nil {
		t.Errorf("Check: %v", err)
	}
}

// With no free file descriptors, Check ends its pass with the error and
// deletes and reports nothing, because the error says nothing about the
// files. See docs/adr/0065-cache-lock-waits.md.
func TestCheckOutOfDescriptors(t *testing.T) {
	e := newChecked(t)
	e.read()
	before := e.files()

	var lim syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &lim); err != nil {
		t.Fatal(err)
	}
	low := lim
	low.Cur = 64
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &low); err != nil {
		t.Skipf("lower the descriptor limit: %v", err)
	}
	var open []*os.File
	restore := func() {
		for _, f := range open {
			_ = f.Close()
		}
		open = nil
		_ = syscall.Setrlimit(syscall.RLIMIT_NOFILE, &lim)
	}
	defer restore()
	for {
		f, err := os.Open(os.DevNull)
		if errors.Is(err, syscall.EMFILE) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		open = append(open, f)
	}
	err := e.c.Check(t.Context())
	restore()

	if !errors.Is(err, syscall.EMFILE) {
		t.Fatalf("Check = %v, want EMFILE", err)
	}
	if len(e.corrupt) != 0 {
		t.Fatalf("reported %q", e.corrupt)
	}
	if after := e.files(); !slices.Equal(before, after) {
		t.Fatalf("files changed from %v to %v", before, after)
	}
}
