package smarthttp_test

import (
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

// With a budget of one byte, every request that releases the repository
// evicts it, so fetches and pushes race eviction and rematerialization.
func TestEvictionRace(t *testing.T) {
	a := allow
	a.cacheMax = 1
	e := newEnv(t, a)
	e.commit()
	url := e.url + "/acme/widgets"
	w := work(t, url)

	var done atomic.Bool
	errs := make(chan error, 4)
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			for !done.Load() {
				dst := filepath.Join(t.TempDir(), "clone")
				if out, err := gitErr(t, "", "clone", "-q", url, dst); err != nil {
					errs <- fmt.Errorf("clone: %w\n%s", err, out)
					return
				}
				if out, err := gitErr(t, dst, "fsck", "--full", "--strict"); err != nil {
					errs <- fmt.Errorf("fsck: %w\n%s", err, out)
					return
				}
			}
		})
	}
	var last string
	for i := range 6 {
		last = commitFile(t, w, fmt.Sprint("f", i), []byte(fmt.Sprint(i)))
		git(t, w, "push", "-q", "origin", "HEAD:main")
	}
	done.Store(true)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if got := e.refs()["refs/heads/main"]; got != last {
		t.Fatalf("main = %s, want %s", got, last)
	}
}
