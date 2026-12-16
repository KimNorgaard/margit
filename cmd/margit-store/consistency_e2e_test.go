//go:build e2e

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// branchLog is the history of a branch that one writer pushes to.
type branchLog struct {
	name string

	// commits has the commits in push order, and index the place of each.
	commits []string
	index   map[string]int64

	// started and acked are the last commit whose push began and the last whose
	// push succeeded, or -1.
	started, acked atomic.Int64
}

// TestCacheConsistency pushes and fetches through two pods while the
// repository is compacted. One pod evicts it after every request and is killed
// again and again. Every fetch has each push that was acknowledged before it
// began, on either pod, and all objects of it.
func TestCacheConsistency(t *testing.T) {
	isolate(t)
	const pushes = 8
	e := newCrashEnv(t, newCrashSeed(t), "")
	e.flags = []string{"-cache-max-bytes=1"}
	e.start()

	// pod returns a pod's address and the number of kills begun so far. A
	// request may fail when a kill began before it ended.
	var (
		mu     sync.RWMutex
		killed atomic.Int64
	)
	pod := func(child bool) (string, int64) {
		if !child {
			return e.second, 0
		}
		mu.RLock()
		defer mu.RUnlock()
		return e.addr, killed.Load()
	}
	mayFail := func(child bool, before int64) bool { return child && killed.Load() != before }

	work := e.seed.work
	logs := make([]*branchLog, 4)
	for i := range logs {
		l := &branchLog{name: fmt.Sprintf("refs/heads/w%d", i), index: map[string]int64{}}
		l.started.Store(-1)
		l.acked.Store(-1)
		mustGit(t, work, "checkout", "-q", "--detach", e.seed.base)
		for n := range pushes {
			if err := os.WriteFile(filepath.Join(work, "file"), fmt.Appendf(nil, "%d %d", i, n), 0o600); err != nil {
				t.Fatal(err)
			}
			mustGit(t, work, "commit", "-q", "-a", "-m", "c")
			c := mustGit(t, work, "rev-parse", "HEAD")
			l.commits, l.index[c] = append(l.commits, c), int64(n)
		}
		logs[i] = l
	}

	// push pushes a writer's commits in turn. After a kill, or when a
	// compaction folded the entry before the pod read the manifest back, it
	// doesn't know whether the push landed, so it pushes the same commit again.
	push := func(l *branchLog, child bool) {
		for n, c := range l.commits {
			l.started.Store(int64(n))
			for {
				addr, before := pod(child)
				out, err := git(t, work, "push", "-q", e.seed.url(addr), c+":"+l.name)
				if err == nil {
					break
				}
				if !mayFail(child, before) && !strings.Contains(string(out), "the push may have succeeded") {
					t.Errorf("push %d to %s: %v\n%s", n, l.name, err, out)
					return
				}
			}
			l.acked.Store(int64(n))
		}
	}

	// fetch fetches into dir, which is a mirror or doesn't exist, and checks
	// what it got. It reports whether the pod answered.
	fetch := func(dir string, child bool) bool {
		least := make([]int64, len(logs))
		for i, l := range logs {
			least[i] = l.acked.Load()
		}
		addr, before := pod(child)
		args := []string{"clone", "-q", "--mirror", e.seed.url(addr), dir}
		if _, err := os.Stat(dir); err == nil {
			args = []string{"--git-dir=" + dir, "fetch", "-q", "--prune", e.seed.url(addr), "+refs/*:refs/*"}
		}
		if out, err := git(t, work, args...); err != nil {
			if !mayFail(child, before) {
				t.Errorf("git %s: %v\n%s", args[0], err, out)
			}
			return false
		}
		if out, err := git(t, dir, "fsck", "--full"); err != nil {
			t.Errorf("fsck: %v\n%s", err, out)
		}
		out, err := git(t, dir, "for-each-ref", "--format=%(refname) %(objectname)")
		if err != nil {
			t.Errorf("for-each-ref: %v\n%s", err, out)
		}
		refs := map[string]string{}
		for line := range strings.Lines(string(out)) {
			name, oid, _ := strings.Cut(strings.TrimSpace(line), " ")
			refs[name] = oid
		}
		for i, l := range logs {
			got, ok := l.index[refs[l.name]]
			if !ok {
				got = -1
				if refs[l.name] != "" {
					t.Errorf("%s is at %s, which was never pushed to it", l.name, refs[l.name])
				}
			}
			if most := l.started.Load(); got < least[i] || got > most {
				t.Errorf("a fetch from %s has push %d of %s, want %d to %d", addr, got, l.name, least[i], most)
			}
		}
		return true
	}

	var writers, others sync.WaitGroup
	var done atomic.Bool
	for i, l := range logs {
		writers.Go(func() { push(l, i%2 == 0) })
	}
	var fetched [2]atomic.Int64
	for i := range 4 {
		child, fresh := i%2 == 0, i < 2
		root := t.TempDir()
		others.Go(func() {
			for n := 0; !done.Load(); n++ {
				dir := filepath.Join(root, "mirror")
				if fresh {
					dir = filepath.Join(root, fmt.Sprint(n))
				}
				if fetch(dir, child) {
					fetched[i%2].Add(1)
				}
			}
		})
	}
	var compactions int
	others.Go(func() {
		for !done.Load() {
			e.command("crash-compact", t.TempDir(), e.seed.repoID)
			compactions++
		}
	})
	restart := func() {
		mu.Lock()
		defer mu.Unlock()
		killed.Add(1)
		e.child.kill(t)
		e.start()
	}
	others.Go(func() {
		for !done.Load() {
			restart()
			time.Sleep(2 * time.Second)
		}
	})
	writers.Wait()
	kills := killed.Load()
	done.Store(true)
	others.Wait()
	t.Logf("%d and %d fetches, %d compactions, %d kills", fetched[0].Load(), fetched[1].Load(), compactions, kills)
	if fetched[0].Load() == 0 || fetched[1].Load() == 0 || compactions == 0 || kills < 2 {
		t.Error("a pod answered no fetch, nothing was compacted, or the pod was killed less than twice")
	}

	for _, child := range []bool{true, false} {
		if !fetch(filepath.Join(t.TempDir(), "last"), child) {
			t.Error("the last fetch failed")
		}
	}
	e.verify(e.seed.base)
	if left, err := filepath.Glob(filepath.Join(e.cacheDir, "*.git")); err != nil || len(left) != 0 {
		t.Errorf("the pod with a budget of 1 byte still caches %v, %v", left, err)
	}
}
