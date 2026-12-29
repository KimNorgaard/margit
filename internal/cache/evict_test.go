package cache_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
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

// fleet is several repositories in one fake store and a cache over them.
type fleet struct {
	t       *testing.T
	s       *fake.Store
	dir     string
	c       *cache.Cache
	evicted []int64
	mu      sync.Mutex
}

func newFleet(t *testing.T) *fleet {
	t.Helper()
	return &fleet{t: t, s: fake.New(nil), dir: t.TempDir()}
}

// open builds the cache with budget max over g, or the fleet's store when g
// is nil.
func (f *fleet) open(maxBytes int64, g objectstore.Getter) {
	if g == nil {
		g = f.s
	}
	f.c = cache.New(f.dir, g, wal.NewGuard(g, signingtest.Verifier(f.t, fake.New(time.Now))), cache.Options{MaxBytes: maxBytes, OnEvict: func(n int64) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.evicted = append(f.evicted, n)
	}})
}

// repo creates a repository with one commit of n random bytes, which don't
// compress, and returns its ID.
func (f *fleet) repo(n int) string {
	f.t.Helper()
	id := ulid.New(time.Now())
	w := wal.NewWriter(f.s, wal.NewGuard(f.s, signingtest.Verifier(f.t, fake.New(time.Now))), signingtest.Signer(), time.Now)
	snap, err := w.Create(f.t.Context(), wal.Actor{}, id, "org", strings.ToLower(id), []byte("refs/heads/main"))
	if err != nil {
		f.t.Fatal(err)
	}
	e := &env{t: f.t, s: f.s, w: w, src: f.t.TempDir()}
	git(f.t, e.src, nil, "init", "-q", "-b", "main")
	blob := make([]byte, n)
	_, _ = rand.Read(blob)
	if err := os.WriteFile(filepath.Join(e.src, "blob"), blob, 0o600); err != nil {
		f.t.Fatal(err)
	}
	git(f.t, e.src, nil, "add", "blob")
	git(f.t, e.src, nil, "commit", "-q", "-m", "blob")
	c := git(f.t, e.src, nil, "rev-parse", "HEAD")
	data, index := e.pack(c)
	if _, err := w.Push(f.t.Context(), wal.Actor{}, id, snap,
		[]*margitv1.RefUpdate{{Ref: []byte("refs/heads/main"), NewOid: c}},
		&wal.Pack{Data: bytes.NewReader(data), Index: bytes.NewReader(index)}, nil); err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f *fleet) read(id string) {
	f.t.Helper()
	if err := f.c.Read(f.t.Context(), id, f.current(id), func(context.Context, string, manifest.Snapshot) error { return nil }); err != nil {
		f.t.Fatal(err)
	}
}

// current reads id's manifest from the store.
func (f *fleet) current(id string) manifest.Snapshot {
	f.t.Helper()
	snap, err := manifest.Read(f.t.Context(), f.s, id)
	if err != nil {
		f.t.Fatal(err)
	}
	return snap
}

func (f *fleet) gitDir(id string) string { return filepath.Join(f.dir, id+".git") }

func (f *fleet) cached(id string) bool {
	_, err := os.Stat(f.gitDir(id))
	return err == nil
}

// size sums the regular files of a cached repository.
func (f *fleet) size(id string) int64 {
	f.t.Helper()
	var n int64
	err := filepath.WalkDir(f.gitDir(id), func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			info, err := d.Info()
			if err != nil {
				return err
			}
			n += info.Size()
		}
		return nil
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return n
}

// measure reads each repository into an unbounded cache and returns its
// size there, then empties the cache.
func (f *fleet) measure(ids ...string) []int64 {
	f.t.Helper()
	f.open(0, nil)
	out := make([]int64, len(ids))
	for i, id := range ids {
		f.read(id)
		out[i] = f.size(id)
	}
	if err := cache.Clean(f.dir); err != nil {
		f.t.Fatal(err)
	}
	return out
}

func (f *fleet) want(present, gone []string) {
	f.t.Helper()
	for _, id := range present {
		if !f.cached(id) {
			f.t.Errorf("%s was evicted", id)
		}
	}
	for _, id := range gone {
		if f.cached(id) {
			f.t.Errorf("%s is still cached", id)
		}
	}
}

// hold runs a Read of id whose fn blocks until the returned func is called,
// which then waits for the Read to return.
func (f *fleet) hold(id string) func() {
	f.t.Helper()
	in, out, done := make(chan struct{}), make(chan struct{}), make(chan error)
	target := f.current(id)
	go func() {
		done <- f.c.Read(context.WithoutCancel(f.t.Context()), id, target, func(context.Context, string, manifest.Snapshot) error {
			close(in)
			<-out
			return nil
		})
	}()
	<-in
	return func() {
		close(out)
		if err := <-done; err != nil {
			f.t.Fatal(err)
		}
	}
}

func TestEvictLeastRecentlyUsed(t *testing.T) {
	f := newFleet(t)
	a, b, c := f.repo(8000), f.repo(8000), f.repo(8000)
	sizes := f.measure(a, b, c)
	f.open(sizes[0]+sizes[1]+sizes[2]-1, nil)

	f.read(a)
	f.read(b)
	f.read(a)
	f.read(c)
	f.want([]string{a, c}, []string{b})
	if len(f.evicted) != 1 || f.evicted[0] != sizes[1] {
		t.Fatalf("OnEvict got %v, want [%d]", f.evicted, sizes[1])
	}

	// An evicted repository reconciles again.
	f.read(b)
	f.want([]string{c, b}, []string{a})
	git(t, f.gitDir(b), nil, "--git-dir=.", "fsck", "--full", "--strict")
}

func TestEvictOffByDefault(t *testing.T) {
	f := newFleet(t)
	a, b := f.repo(100), f.repo(100)
	f.open(0, nil)
	f.read(a)
	f.read(b)
	f.want([]string{a, b}, nil)
}

func TestEvictLargerThanBudgetFirst(t *testing.T) {
	f := newFleet(t)
	a, big := f.repo(1000), f.repo(1000)
	sizes := f.measure(a, big)
	budget := sizes[0] + sizes[1] + 100
	f.open(budget, nil)
	f.read(a)
	f.read(big)

	// A push makes big larger than the whole budget. Least recently used
	// order would evict a first and then big anyway.
	err := f.c.Write(t.Context(), big, func(gitDir string, _ manifest.Snapshot) error {
		return os.WriteFile(filepath.Join(gitDir, "objects", "pack", "pushed"), make([]byte, budget), 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}
	f.want([]string{a}, []string{big})

	// A cold repository larger than the budget is still served.
	f.open(1, nil)
	f.read(big)
	f.want(nil, []string{big})
}

func TestEvictSkipsPinned(t *testing.T) {
	f := newFleet(t)
	a, b := f.repo(1000), f.repo(1000)
	f.open(1, nil)

	release := f.hold(a)
	f.read(b)
	f.want([]string{a}, []string{b})
	git(t, f.gitDir(a), nil, "--git-dir=.", "fsck", "--full", "--strict")
	release()
	f.want(nil, []string{a})
}

func TestWriteCountsWhatGitWrites(t *testing.T) {
	f := newFleet(t)
	a, b := f.repo(1000), f.repo(1000)
	sizes := f.measure(a, b)
	f.open(sizes[0]+sizes[1]+1000, nil)
	f.read(b)
	f.read(a)

	// What receive-pack writes, after a's reconcile found it current.
	err := f.c.Write(t.Context(), a, func(gitDir string, _ manifest.Snapshot) error {
		return os.WriteFile(filepath.Join(gitDir, "objects", "pack", "pushed"), make([]byte, 2000), 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}
	f.want([]string{a}, []string{b})
}

// A killed push's quarantine is gone before the walk, so it evicts nothing.
func TestWriteDoesNotCountQuarantine(t *testing.T) {
	f := newFleet(t)
	a, b := f.repo(1000), f.repo(1000)
	sizes := f.measure(a, b)
	f.open(sizes[0]+sizes[1]+1000, nil)
	f.read(b)
	f.read(a)
	err := f.c.Write(t.Context(), a, func(gitDir string, _ manifest.Snapshot) error {
		return os.WriteFile(filepath.Join(gitDir, "objects", "tmp_objdir-incoming-x"), make([]byte, 2000), 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}
	f.want([]string{a, b}, nil)
}

func TestFailedReconcileMeasured(t *testing.T) {
	f := newFleet(t)
	a := f.repo(8000)
	f.open(1000, nil)

	// The download fails before any pack file lands, so the walk replaces
	// the reservation with nothing and there is nothing to evict.
	f.s.Add(fake.Rule{Op: fake.OpGet, Key: "repos/*/packs/*.pack", Times: 1, Fault: fake.Fail(objectstore.ErrUnknownOutcome)})
	if err := f.c.Read(t.Context(), a, f.current(a), func(context.Context, string, manifest.Snapshot) error { return nil }); err == nil {
		t.Fatal("Read succeeded with a failing pack download")
	}
	if len(f.evicted) != 0 {
		t.Fatalf("OnEvict got %v after a reconcile that downloaded nothing", f.evicted)
	}
}

func TestFailedRemoval(t *testing.T) {
	f := newFleet(t)
	a, b := f.repo(1000), f.repo(1000)
	f.open(1, nil)

	release := f.hold(a)
	packDir := filepath.Join(f.gitDir(a), "objects", "pack")
	if err := os.Chmod(packDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(packDir, 0o700) })

	// The removal fails once a is released, and evict gives up on it instead
	// of trying again.
	release()
	if !f.cached(a) || len(f.evicted) != 0 {
		t.Fatalf("a cached = %v, OnEvict got %v, want a kept and no eviction", f.cached(a), f.evicted)
	}

	// What is left still counts, so the next eviction removes it.
	if err := os.Chmod(packDir, 0o700); err != nil {
		t.Fatal(err)
	}
	release = f.hold(b)
	f.want([]string{b}, []string{a})
	release()
}

// gate is a Getter whose pack downloads for the given repositories block until
// each of them has started one.
type gate struct {
	objectstore.Getter

	ids     []string
	arrived sync.WaitGroup
	open    chan struct{}
	once    sync.Map
}

func newGate(g objectstore.Getter, ids ...string) *gate {
	gt := &gate{Getter: g, ids: ids, open: make(chan struct{})}
	gt.arrived.Add(len(ids))
	return gt
}

func (g *gate) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	for _, id := range g.ids {
		if strings.HasPrefix(key, "repos/"+id+"/packs/") && strings.HasSuffix(key, ".pack") {
			if _, seen := g.once.LoadOrStore(id, true); !seen {
				g.arrived.Done()
				<-g.open
			}
		}
	}
	return g.Getter.Get(ctx, key, v)
}

func TestReconcileEvictsBeforeDownload(t *testing.T) {
	f := newFleet(t)
	a, b, c := f.repo(8000), f.repo(8000), f.repo(8000)
	sizes := f.measure(a, b, c)
	g := newGate(f.s, c)
	f.open(sizes[0]+sizes[1]+sizes[2]/2, g)
	f.read(a)
	f.read(b)

	done := make(chan struct{})
	go func() {
		defer close(done)
		f.read(c)
	}()
	g.arrived.Wait()
	f.want([]string{b}, []string{a})
	close(g.open)
	<-done

	// The eviction ran under c's lock, so it is reported when c's call ends.
	if len(f.evicted) != 1 || f.evicted[0] != sizes[0] {
		t.Fatalf("OnEvict got %v, want [%d]", f.evicted, sizes[0])
	}
}

func TestOnEvictWithoutLock(t *testing.T) {
	f := newFleet(t)
	a, b := f.repo(8000), f.repo(8000)
	sizes := f.measure(a, b)
	reentered := make(chan error, 1)
	bt := f.current(b)
	f.c = cache.New(f.dir, f.s, wal.NewGuard(f.s, signingtest.Verifier(f.t, fake.New(time.Now))), cache.Options{MaxBytes: sizes[0] + sizes[1]/2, OnEvict: func(int64) {
		// b's reconcile evicts a. Reading b here would wait forever on b's
		// lock if OnEvict ran inside that reconcile.
		done := make(chan error, 1)
		go func() {
			done <- f.c.Read(context.WithoutCancel(t.Context()), b, bt, func(context.Context, string, manifest.Snapshot) error { return nil })
		}()
		select {
		case err := <-done:
			reentered <- err
		case <-time.After(5 * time.Second):
			reentered <- errors.New("OnEvict ran under b's lock")
		}
	}})
	f.read(a)
	f.read(b)
	if err := <-reentered; err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentReconcilesReserve(t *testing.T) {
	f := newFleet(t)
	a, b, c := f.repo(8000), f.repo(8000), f.repo(8000)
	sizes := f.measure(a, b, c)
	// a fits with either b or c, but not with both.
	g := newGate(f.s, b, c)
	f.open(sizes[0]+sizes[1]+sizes[2]/2, g)
	f.read(a)

	var wg sync.WaitGroup
	wg.Go(func() { f.read(b) })
	wg.Go(func() { f.read(c) })
	g.arrived.Wait()
	f.want(nil, []string{a})
	close(g.open)
	wg.Wait()
	f.want([]string{b, c}, nil)
}

func TestReconcilePrunesBeforeDownload(t *testing.T) {
	e := newEnv(t)
	c1 := e.commit()
	e.push("refs/heads/main", "", c1, c1)
	e.read()
	old := e.packFiles()

	data, index := e.pack(c1)
	u := ulid.New(time.Now())
	pack := &margitv1.Pack{
		Data:  e.put("repos/"+repoID+"/packs/"+u+".pack", data),
		Index: e.put("repos/"+repoID+"/packs/"+u+".idx", index),
	}
	e.rewrite(func(m *margitv1.Manifest) { m.Packs = []*margitv1.Pack{pack} })

	// The hook runs on a download goroutine, where t.Fatal must not be called.
	var during []string
	var duringErr error
	called := false
	g := &hookGetter{Getter: e.s, key: pack.GetData().GetKey(), fn: func() {
		called = true
		var entries []os.DirEntry
		entries, duringErr = os.ReadDir(filepath.Join(e.gitDir(), "objects", "pack"))
		for _, d := range entries {
			// The index downloads at the same time.
			if !strings.HasPrefix(d.Name(), "tmp-") {
				during = append(during, d.Name())
			}
		}
	}}
	e.c = cache.New(e.dir, g, wal.NewGuard(g, signingtest.Verifier(e.t, fake.New(time.Now))), cache.Options{})
	e.read()
	if !called {
		t.Fatal("the new pack wasn't downloaded")
	}
	if duringErr != nil {
		t.Fatal(duringErr)
	}
	for _, f := range during {
		for _, o := range old {
			if f == o {
				t.Fatalf("old pack file %s was on disk during the new download, files %v", o, during)
			}
		}
	}
	if len(during) != 0 {
		t.Fatalf("pack files during the download %v, want none", during)
	}
}

// hookGetter calls fn before it gets key.
type hookGetter struct {
	objectstore.Getter

	key string
	fn  func()
}

func (g *hookGetter) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	if key == g.key && g.fn != nil {
		g.fn()
	}
	return g.Getter.Get(ctx, key, v)
}
