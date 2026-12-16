//go:build e2e

package failpoint_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/failpoint"
)

// TestHit checks that only the named point blocks, and only once its file can
// be created.
func TestHit(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "armed")
	held := filepath.Join(dir, "held")
	t.Setenv("MARGIT_FAILPOINT", "point")
	t.Setenv("MARGIT_FAILPOINT_HELD", held)
	failpoint.Hit("point")

	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	failpoint.Hit("other")
	if _, err := os.Stat(held); err == nil {
		t.Fatal("another point created the file")
	}

	returned := make(chan struct{})
	go func() {
		failpoint.Hit("point")
		close(returned)
	}()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		if _, err := os.Stat(held); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the point created no file")
		}
	}
	select {
	case <-returned:
		t.Fatal("the point didn't block")
	case <-time.After(50 * time.Millisecond):
	}
}
