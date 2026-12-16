//go:build !e2e

package failpoint_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/KimNorgaard/margit/internal/failpoint"
)

// TestHitOff checks that a build without the e2e tag ignores an armed point.
func TestHitOff(t *testing.T) {
	held := filepath.Join(t.TempDir(), "held")
	t.Setenv("MARGIT_FAILPOINT", "point")
	t.Setenv("MARGIT_FAILPOINT_HELD", held)
	failpoint.Hit("point")
	if _, err := os.Stat(held); err == nil {
		t.Fatal("the point created its file")
	}
}
