package maintenance

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"iter"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/compact"
	"github.com/KimNorgaard/margit/internal/gc"
	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/lease"
	"github.com/KimNorgaard/margit/internal/objectstore"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/wal"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
)

// git runs git in dir with the host's configuration switched off.
func git(t *testing.T, dir, stdin string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(context.WithoutCancel(t.Context()), "git", args...)
	cmd.Dir, cmd.Stdin = dir, strings.NewReader(stdin)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

// pushPacks makes compact.RepackAt pushes, each with a pack of one new blob,
// so the repository is due for its packs.
func (e *env) pushPacks() {
	e.t.Helper()
	src := e.t.TempDir()
	git(e.t, src, "", "init", "-q", "--bare")
	for i := range compact.RepackAt {
		blob := git(e.t, src, fmt.Sprintf("blob %d", i), "hash-object", "-w", "--stdin")
		base := filepath.Join(e.t.TempDir(), "p")
		hash := git(e.t, src, blob+"\n", "pack-objects", "-q", base)
		data, err := os.ReadFile(base + "-" + hash + ".pack")
		if err != nil {
			e.t.Fatal(err)
		}
		index, err := os.ReadFile(base + "-" + hash + ".idx")
		if err != nil {
			e.t.Fatal(err)
		}
		snap := e.snap()
		oid := fmt.Sprintf("%040x", snap.Manifest.GetSeq())
		update := []*margitv1.RefUpdate{{Ref: []byte("refs/heads/p" + oid[32:]), NewOid: oid}}
		if _, err := e.w.Push(e.t.Context(), wal.Actor{}, repoID, snap, update, &wal.Pack{Data: bytes.NewReader(data), Index: bytes.NewReader(index)}, nil); err != nil {
			e.t.Fatal(err)
		}
	}
}

// counting counts the pack downloads that pass through it.
type counting struct {
	*fake.Store
	packs atomic.Int64
}

func (c *counting) Get(ctx context.Context, key string, v objectstore.Version) (*objectstore.Object, error) {
	if strings.HasSuffix(key, ".pack") {
		c.packs.Add(1)
	}
	return c.Store.Get(ctx, key, v)
}

// TestRepackBackoff checks that a repack that always fails backs off, and
// that the same compaction still folds. Sweeps run a minute apart.
func TestRepackBackoff(t *testing.T) {
	e := newEnv(t)
	e.pushPacks()
	e.push(FoldAt)
	m := e.maintainer()
	c := &counting{Store: e.s}
	m.cfg.Compactor = compact.New(c, gitexectest.Runner(), t.TempDir(), e.clock.now)
	m.sweep(t.Context())
	m.take()
	m.mu.Lock()
	clear(m.pending)
	m.mu.Unlock()
	e.clock.add(FoldAge)

	e.s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/packs/*", Fault: fake.Fail(errors.New("refused"))})
	for i := range 10 {
		e.sweep(m)
		if i == 0 && len(e.snap().Manifest.GetEntries()) != 0 {
			t.Fatalf("%d entries left after the first failed repack, want them folded", len(e.snap().Manifest.GetEntries()))
		}

		// Only the repack backs off, so later entries still fold.
		if m.compactBackoff[repoID].waits(e.clock.now()) {
			t.Fatalf("sweep %d: the whole compaction backs off after a failed repack", i)
		}
		e.push(FoldAt / 4)
		e.clock.add(SweepEvery)
	}
	e.clock.add(FoldAge)
	e.sweep(m)
	if n := len(e.snap().Manifest.GetEntries()); n >= FoldAt {
		t.Errorf("%d entries left, want them folded", n)
	}
	if tries := c.packs.Load() / compact.RepackAt; tries == 0 || tries > 3 {
		t.Errorf("the rollup was downloaded %d times in 10 sweeps, want 1 to 3", tries)
	}
	if n := len(e.snap().Manifest.GetPacks()); n != compact.RepackAt {
		t.Errorf("%d packs, want the %d pushed", n, compact.RepackAt)
	}
}

// TestCompactionBackoff checks that a compaction whose checkpoint upload
// always fails backs off, so it leaves few orphan packs.
func TestCompactionBackoff(t *testing.T) {
	e := newEnv(t)
	e.pushPacks()
	m := e.maintainer()
	e.s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/checkpoints/*", Fault: fake.Fail(errors.New("refused"))})
	for range 10 {
		e.sweep(m)
		e.clock.add(SweepEvery)
	}
	live := map[string]bool{}
	for _, p := range e.snap().Manifest.GetPacks() {
		live[p.GetData().GetKey()] = true
	}
	orphans := 0
	for o, err := range e.s.List(t.Context(), "repos/"+repoID+"/packs/", "") {
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasSuffix(o.Key, ".pack") && !live[o.Key] {
			orphans++
		}
	}
	if orphans == 0 || orphans > 3 {
		t.Errorf("%d orphan packs after 10 sweeps, want 1 to 3", orphans)
	}
}

func TestBackOff(t *testing.T) {
	errRepack := repackErr(t)
	errFold := errors.New("checkpoint upload failed")
	e := newEnv(t)
	m := e.maintainer()
	ctx := t.Context()
	waits := func() (repack, whole bool) {
		now := e.clock.now()
		return m.repackBackoff[repoID].waits(now), m.compactBackoff[repoID].waits(now)
	}
	check := func(step string, repack, whole bool) {
		t.Helper()
		if r, w := waits(); r != repack || w != whole {
			t.Fatalf("%s: repack backoff %v, compaction backoff %v, want %v and %v", step, r, w, repack, whole)
		}
	}

	m.backOff(ctx, repoID, true, true, errRepack)
	check("failed repack", true, false)
	m.backOff(ctx, repoID, false, true, nil)
	check("fold alone", true, false)
	m.backOff(ctx, repoID, true, true, nil)
	check("successful repack", false, false)

	m.backOff(ctx, repoID, true, true, compact.ErrConflict)
	check("conflict", false, false)
	m.backOff(ctx, repoID, true, true, errors.Join(errRepack, compact.ErrConflict))
	check("failed repack and conflict", true, false)
	m.backOff(ctx, repoID, true, true, nil)

	m.backOff(ctx, repoID, true, true, errors.Join(errRepack, errFold))
	check("both failed", true, true)
	// A failed repack with nothing to fold returns no snapshot, and keeps
	// the backoff of the whole compaction.
	m.backOff(ctx, repoID, true, false, errRepack)
	check("failed repack, nothing folded", true, true)
	// An error before the repack doesn't clear the repack backoff.
	m.backOff(ctx, repoID, true, false, errFold)
	check("failed manifest read", true, true)
	m.backOff(ctx, repoID, true, true, nil)
	check("success", false, false)

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	m.backOff(canceled, repoID, true, true, errors.Join(errRepack, context.Canceled))
	check("canceled", false, false)

	// The wait doubles from FirstBackoff up to MaxBackoff.
	for _, want := range []time.Duration{5, 10, 20, 40, 60, 60} {
		m.backOff(ctx, repoID, true, true, errFold)
		if got := m.compactBackoff[repoID].until.Sub(e.clock.now()); got != want*time.Minute {
			t.Fatalf("wait %v, want %v", got, want*time.Minute)
		}
	}

	// A repository that fails for days still waits, and the shift never
	// overflows.
	for range 100 {
		m.backOff(ctx, repoID, true, true, errFold)
	}
	if got := m.compactBackoff[repoID].until.Sub(e.clock.now()); got != MaxBackoff {
		t.Fatalf("wait %v after 100 failures, want %v", got, MaxBackoff)
	}
}

// blockingList blocks every listing until release is closed, whatever its
// context does.
type blockingList struct {
	*fake.Store
	release chan struct{}
	entered chan struct{}
	once    sync.Once
}

func (b *blockingList) List(ctx context.Context, prefix, delimiter string) iter.Seq2[objectstore.Entry, error] {
	b.once.Do(func() { close(b.entered) })
	<-b.release
	return b.Store.List(ctx, prefix, delimiter)
}

// TestGCBesideSweeps checks that a GC that hangs delays no sweep, and that
// hold returns only after GC stops.
func TestGCBesideSweeps(t *testing.T) {
	e := newEnv(t)
	m := e.maintainer()
	m.cfg.Now = time.Now
	m.lease = lease.New(e.s, LeaseKey, []byte("0123456789abcdef"), time.Now)
	m.sweepEvery, m.renewEvery = time.Millisecond, time.Millisecond
	blocked := &blockingList{Store: e.s, release: make(chan struct{}), entered: make(chan struct{})}
	m.cfg.GC = gc.New(blocked, time.Now, m.cfg.Log)
	var sweeps atomic.Int64
	m.cfg.Store = &listCounter{store: e.s, n: &sweeps}
	if ok, err := m.lease.TryAcquire(t.Context()); !ok || err != nil {
		t.Fatalf("TryAcquire = %v, %v", ok, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		m.hold(ctx)
		close(done)
	}()
	<-blocked.entered
	start := sweeps.Load()
	waitFor(t, "sweeps while GC hangs", func() bool { return sweeps.Load() >= start+3 })

	cancel()
	select {
	case <-done:
		t.Fatal("hold returned while GC still ran")
	case <-time.After(100 * time.Millisecond):
	}
	close(blocked.release)
	<-done
}

// listCounter counts listings of names/, one for each sweep.
type listCounter struct {
	store
	n *atomic.Int64
}

func (l *listCounter) List(ctx context.Context, prefix, delimiter string) iter.Seq2[objectstore.Entry, error] {
	if prefix == "names/" {
		l.n.Add(1)
	}
	return l.store.List(ctx, prefix, delimiter)
}

// repackErr returns the error of a compaction whose repack failed with
// nothing to fold.
func repackErr(t *testing.T) error {
	t.Helper()
	e := newEnv(t)
	e.pushPacks()
	e.s.Add(fake.Rule{Op: fake.OpPut, Key: "repos/*/packs/*", Fault: fake.Fail(errors.New("refused"))})
	_, err := compact.New(e.s, gitexectest.Runner(), t.TempDir(), e.clock.now).Compact(t.Context(), repoID, 0, true)
	if !errors.Is(err, compact.ErrRepack) || !strings.Contains(err.Error(), "repack failed: ") {
		t.Fatalf("Compact = %v, want a repack error", err)
	}
	return err
}

// A repository in backoff isn't queued for what backs off.
func TestBackoffNotQueued(t *testing.T) {
	for name, set := range map[string]func(m *Maintainer, now time.Time){
		"repack":     func(m *Maintainer, now time.Time) { m.repackBackoff[repoID] = (*backoff)(nil).fail(now) },
		"compaction": func(m *Maintainer, now time.Time) { m.compactBackoff[repoID] = (*backoff)(nil).fail(now) },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.pushPacks()
			m := e.maintainer()
			set(m, e.clock.now())
			m.sweep(t.Context())
			if j, ok := m.take(); ok {
				t.Fatalf("queued %v during its backoff", j)
			}
			e.clock.add(FirstBackoff)
			m.sweep(t.Context())
			if _, ok := m.take(); !ok {
				t.Fatal("not queued after its backoff")
			}
		})
	}
}
