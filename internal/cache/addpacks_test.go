package cache_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/manifest"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/ulid"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// packGets counts the requests for pack files.
type packGets struct {
	objectstore.Getter
	n atomic.Int64
}

func (g *packGets) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	if strings.Contains(key, "/packs/") {
		g.n.Add(1)
	}
	return g.Getter.Get(ctx, key, v)
}

// write runs fn in a Write of the repository.
func (e *env) write(fn func()) {
	e.t.Helper()
	if err := e.c.Write(e.t.Context(), repoID, func(string, manifest.Snapshot) error {
		fn()
		return nil
	}); err != nil {
		e.t.Fatal(err)
	}
}

// compacted replaces the pack at index i of the manifest with a new one of revs, as
// a compaction does.
func (e *env) compacted(i int, revs ...string) {
	e.t.Helper()
	data, index := e.pack(revs...)
	key := "repos/" + repoID + "/packs/" + ulid.New(time.Now())
	merged := &margitv1.Pack{Data: e.put(key+".pack", data), Index: e.put(key+".idx", index)}
	e.rewrite(func(m *margitv1.Manifest) { m.Packs[i] = merged })
}

// AddPacks brings in the new packs of each newer manifest and changes nothing else.
func TestAddPacks(t *testing.T) {
	e := newEnv(t)
	g := &packGets{Getter: e.s}
	e.c = cache.New(e.dir, g, wal.NewGuard(g, signingtest.Verifier(t, fake.New(time.Now))), cache.Options{})
	c1 := e.commit()
	e.push("refs/heads/main", "", c1, c1)

	e.write(func() {
		before := e.files()
		refs, err := os.ReadFile(filepath.Join(e.gitDir(), "packed-refs"))
		if err != nil {
			t.Fatal(err)
		}
		g.n.Store(0)
		prev := c1
		for i := range 2 {
			next := e.commit()
			e.push("refs/heads/dev"+strconv.Itoa(i), "", next, next, "^"+prev)
			prev = next
			for range 2 {
				if err := e.c.AddPacks(t.Context(), repoID, e.snap.Manifest); err != nil {
					t.Fatal(err)
				}
			}
			if n := g.n.Load(); n != int64(2*(i+1)) {
				t.Errorf("%d requests for pack files after push %d, want 2 for each push", n, i)
			}
			if got := git(t, e.gitDir(), nil, "--git-dir=.", "cat-file", "-t", next); got != "commit" {
				t.Errorf("the new object is a %q, want a commit", got)
			}
		}
		after := e.files()
		for _, f := range before {
			if !slices.Contains(after, f) {
				t.Errorf("AddPacks deleted %s", f)
			}
		}
		if len(after) != len(before)+4 {
			t.Errorf("files %v, want only 4 more than %v", after, before)
		}
		if got, err := os.ReadFile(filepath.Join(e.gitDir(), "packed-refs")); err != nil || string(got) != string(refs) {
			t.Errorf("packed-refs = %q, %v, want %q", got, err, refs)
		}
	})
	e.read()
	git(t, e.gitDir(), nil, "--git-dir=.", "fsck", "--full")
}

// AddPacks downloads nothing for a manifest that replaced a pack, whether the pack
// came with the reconcile or with an earlier AddPacks of the same push. A
// descriptor that changed under the same key counts as replaced.
func TestAddPacksAfterCompaction(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(e *env, c1, c2 string)
		added  bool // whether AddPacks brought in the second pack first
	}{
		"reconciled pack": {change: func(e *env, c1, _ string) { e.compacted(0, c1) }},
		"added pack":      {change: func(e *env, c1, c2 string) { e.compacted(1, c2, "^"+c1) }, added: true},
		"changed digest": {change: func(e *env, _, _ string) {
			e.rewrite(func(m *margitv1.Manifest) { m.Packs[1].Data.Sha384[0] ^= 1 })
		}, added: true},
		"changed digest before the original": {change: func(e *env, _, _ string) {
			e.rewrite(func(m *margitv1.Manifest) {
				changed := proto.CloneOf(m.GetPacks()[1])
				changed.Data.Sha384[0] ^= 1
				m.Packs = slices.Insert(m.GetPacks(), 1, changed)
			})
		}, added: true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			g := &packGets{Getter: e.s}
			e.c = cache.New(e.dir, g, wal.NewGuard(g, signingtest.Verifier(t, fake.New(time.Now))), cache.Options{})
			c1 := e.commit()
			e.push("refs/heads/main", "", c1, c1)
			e.write(func() {
				c2 := e.commit()
				e.push("refs/heads/dev", "", c2, c2, "^"+c1)
				if tc.added {
					// A copy, because the change below edits the manifest in place.
					if err := e.c.AddPacks(t.Context(), repoID, proto.CloneOf(e.snap.Manifest)); err != nil {
						t.Fatal(err)
					}
				}
				tc.change(e, c1, c2)
				c3 := e.commit()
				e.push("refs/heads/new", "", c3, c3, "^"+c2)

				before := e.files()
				g.n.Store(0)
				if err := e.c.AddPacks(t.Context(), repoID, e.snap.Manifest); !errors.Is(err, cache.ErrAddPacks) {
					t.Errorf("AddPacks = %v, want ErrAddPacks", err)
				}
				if after := e.files(); g.n.Load() != 0 || !slices.Equal(after, before) {
					t.Errorf("%d requests for pack files, files %v, want none and %v", g.n.Load(), after, before)
				}
			})
		})
	}
}

// A download that fails leaves none of the new packs, even one that was complete.
// The packs from before stay, also those that an earlier AddPacks brought in.
func TestAddPacksFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		fault fake.Fault
		want  error
	}{
		"truncated":  {fake.Truncate(10), cache.ErrCorrupt},
		"corrupt":    {fake.Corrupt(), cache.ErrCorrupt},
		"not found":  {fake.Fail(objectstore.ErrNotFound), objectstore.ErrNotFound},
		"full disk":  {fake.Fail(syscall.ENOSPC), syscall.ENOSPC},
		"full quota": {fake.Fail(syscall.EDQUOT), syscall.EDQUOT},
	} {
		for _, ext := range []string{".pack", ".idx"} {
			t.Run(name+" "+ext, func(t *testing.T) {
				e := newEnv(t)
				c1 := e.commit()
				e.push("refs/heads/main", "", c1, c1)
				e.write(func() {
					prev := c1
					add := func(ref string) {
						next := e.commit()
						e.push(ref, "", next, next, "^"+prev)
						prev = next
					}
					add("refs/heads/a")
					if err := e.c.AddPacks(t.Context(), repoID, e.snap.Manifest); err != nil {
						t.Fatal(err)
					}
					before := e.files()

					// The first of the two new packs arrives whole.
					add("refs/heads/b")
					add("refs/heads/c")
					e.s.Add(fake.Rule{Op: fake.OpGet, Key: "repos/*/packs/*" + ext, Skip: 1, Times: 1, Fault: tc.fault})
					if err := e.c.AddPacks(t.Context(), repoID, e.snap.Manifest); !errors.Is(err, tc.want) {
						t.Fatalf("AddPacks = %v, want %v", err, tc.want)
					}
					if after := e.files(); !slices.Equal(after, before) {
						t.Errorf("files %v after the failure, want %v", after, before)
					}
					if err := e.c.AddPacks(t.Context(), repoID, e.snap.Manifest); err != nil {
						t.Errorf("AddPacks again = %v", err)
					}
				})
				e.read()
				git(t, e.gitDir(), nil, "--git-dir=.", "fsck", "--full")
			})
		}
	}
}

// AddPacks refuses a manifest before it asks the store for any pack.
func TestAddPacksRefused(t *testing.T) {
	const maxAdded = 64 << 20
	e := newEnv(t)
	g := &packGets{Getter: e.s}
	e.c = cache.New(e.dir, g, wal.NewGuard(g, signingtest.Verifier(t, fake.New(time.Now))), cache.Options{})
	c1 := e.commit()
	e.push("refs/heads/main", "", c1, c1)
	if err := e.c.AddPacks(t.Context(), repoID, e.snap.Manifest); err == nil {
		t.Error("AddPacks worked without a Write")
	}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	with := func(prefix string, size uint64) *margitv1.Manifest {
		m := proto.CloneOf(e.snap.Manifest)
		key := prefix + ulid.New(time.Now())
		m.Packs = append(m.Packs, &margitv1.Pack{
			Data:  &margitv1.ObjectRef{Key: key + ".pack", Size: size - 1},
			Index: &margitv1.ObjectRef{Key: key + ".idx", Size: 1},
		})
		return m
	}
	own := "repos/" + repoID + "/packs/"
	e.write(func() {
		for name, tc := range map[string]struct {
			ctx  context.Context
			m    *margitv1.Manifest
			want error
			gets int64
		}{
			"too large": {t.Context(), with(own, maxAdded+1), cache.ErrPackSize, 0},
			"wrong key": {t.Context(), with("repos/other/packs/", 2), cache.ErrPackKey, 0},

			// The object doesn't exist, so the request shows that the size passed.
			"largest":  {t.Context(), with(own, maxAdded), objectstore.ErrNotFound, 1},
			"canceled": {canceled, with(own, 2), context.Canceled, 1},
		} {
			before := e.files()
			g.n.Store(0)
			if err := e.c.AddPacks(tc.ctx, repoID, tc.m); !errors.Is(err, tc.want) {
				t.Errorf("%s: AddPacks = %v, want %v", name, err, tc.want)
			}
			if n := g.n.Load(); n != tc.gets {
				t.Errorf("%s: %d requests for pack files, want %d", name, n, tc.gets)
			}
			if after := e.files(); !slices.Equal(after, before) {
				t.Errorf("%s: files %v, want %v", name, after, before)
			}
		}
	})
}

// adding returns id's manifest with one more pack of size bytes, which it stores.
func (f *fleet) adding(id string, size int) *margitv1.Manifest {
	f.t.Helper()
	e := &env{t: f.t, s: f.s}
	key := "repos/" + id + "/packs/" + ulid.New(time.Now())
	m := f.current(id).Manifest
	m.Packs = append(m.Packs, &margitv1.Pack{Data: e.put(key+".pack", make([]byte, size-100)), Index: e.put(key+".idx", make([]byte, 100))})
	return m
}

// AddPacks fills the budget to its last byte, and past it is refused without a
// download. It never evicts, even a repository that no request uses.
func TestAddPacksBudget(t *testing.T) {
	for name, tc := range map[string]struct {
		spare int64
		want  error
		gets  int64
	}{
		"fits":         {8000, nil, 2},
		"doesn't fit":  {7999, cache.ErrAddPacks, 0},
		"budget spent": {0, cache.ErrAddPacks, 0},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFleet(t)
			a, b := f.repo(8000), f.repo(8000)
			sizes := f.measure(a, b)
			g := &packGets{Getter: f.s}
			f.open(sizes[0]+sizes[1]+tc.spare, g)
			f.read(a)
			m := f.adding(b, 8000)
			if err := f.c.Write(t.Context(), b, func(string, manifest.Snapshot) error {
				g.n.Store(0)
				if err := f.c.AddPacks(t.Context(), b, m); !errors.Is(err, tc.want) {
					t.Errorf("AddPacks = %v, want %v", err, tc.want)
				}
				if n := g.n.Load(); n != tc.gets {
					t.Errorf("%d requests for pack files, want %d", n, tc.gets)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			f.want([]string{a, b}, nil)
			if len(f.evicted) != 0 {
				t.Errorf("OnEvict got %v, want no eviction", f.evicted)
			}
		})
	}
}

// Two pushes to different repositories race for room that only one of them has.
func TestAddPacksConcurrentBudget(t *testing.T) {
	f := newFleet(t)
	ids := []string{f.repo(1000), f.repo(1000)}
	sizes := f.measure(ids...)
	f.open(sizes[0]+sizes[1]+8000, nil)

	var ready, tried, wg sync.WaitGroup
	ready.Add(2)
	tried.Add(2)
	errs := make([]error, 2)
	for i, id := range ids {
		m := f.adding(id, 8000)
		wg.Go(func() {
			if err := f.c.Write(t.Context(), id, func(string, manifest.Snapshot) error {
				ready.Done()
				ready.Wait()
				errs[i] = f.c.AddPacks(t.Context(), id, m)
				tried.Done()
				tried.Wait()
				return nil
			}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if (errs[0] == nil) == (errs[1] == nil) || !errors.Is(errors.Join(errs...), cache.ErrAddPacks) {
		t.Errorf("AddPacks = %v, want one nil and one ErrAddPacks", errs)
	}
	f.want(ids, nil)
	if len(f.evicted) != 0 {
		t.Errorf("OnEvict got %v, want no eviction", f.evicted)
	}
}

// A pass finds damage in a pack that AddPacks brought in, though no reconcile has
// run since.
func TestCheckAfterAddPacks(t *testing.T) {
	for _, ext := range []string{".pack", ".idx"} {
		t.Run(ext, func(t *testing.T) {
			e := newChecked(t)
			var added string
			e.write(func() {
				c2 := e.commit()
				e.push("refs/heads/dev", "", c2, c2, "^"+e.c1)
				if err := e.c.AddPacks(t.Context(), repoID, e.snap.Manifest); err != nil {
					t.Fatal(err)
				}
				key := e.snap.Manifest.GetPacks()[1].GetData().GetKey()
				added = "objects/pack/pack-" + strings.TrimSuffix(filepath.Base(key), ".pack") + ext
			})
			checkPass(t, e.c, t.Context())
			if len(e.corrupt) != 0 {
				t.Fatalf("reported %q in a clean cache", e.corrupt)
			}
			flip(t, filepath.Join(e.gitDir(), added))
			checkPass(t, e.c, t.Context())
			if !slices.Equal(e.corrupt, []string{added}) {
				t.Errorf("reported %q, want %q", e.corrupt, added)
			}
			e.read()
			git(t, e.gitDir(), nil, "--git-dir=.", "fsck", "--full")
		})
	}
}

// A push adds a pack while a pass is between two packs. The race detector finds a map
// that both use, as long as nothing in the test orders the two, so the hook waits
// for the push by looking at the disk.
func TestCheckDuringAddPacks(t *testing.T) {
	f := newFleet(t)
	id := f.repo(1000)
	f.open(0, nil)
	f.read(id)
	m := f.adding(id, 1000)
	idx := filepath.Join(f.gitDir(id), "objects", "pack", "pack-"+filepath.Base(m.GetPacks()[1].GetIndex().GetKey()))

	var wg sync.WaitGroup
	added := false
	hook := func() {
		wg.Go(func() {
			if err := f.c.Write(t.Context(), id, func(string, manifest.Snapshot) error {
				return f.c.AddPacks(t.Context(), id, m)
			}); err != nil {
				t.Error(err)
			}
		})
		for range 1000 {
			if _, err := os.Stat(idx); err == nil {
				added = true
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(100 * time.Millisecond)
	}

	// The second call comes before the index of the only pack is hashed, after the
	// last time that the pass takes the lock.
	ctx := &hookContext{Context: t.Context(), n: 2, hook: hook}
	checkPass(t, f.c, ctx)
	wg.Wait()
	if !added || ctx.n != 0 {
		t.Errorf("the pack was added during the pass: %t, with %d calls left, want true and 0", added, ctx.n)
	}
}
