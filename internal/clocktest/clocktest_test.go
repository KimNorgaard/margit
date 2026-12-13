package clocktest_test

import (
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/clocktest"
)

func TestSuspend(t *testing.T) {
	start := time.Now()
	for _, d := range []time.Duration{8 * 24 * time.Hour, -time.Hour} {
		now := clocktest.Suspend(start.Add(time.Second), d)
		if got := now.Sub(start); got != time.Second {
			t.Errorf("Suspend(%v): monotonic difference %v, want 1s", d, got)
		}
		if got := now.Round(0).Sub(start.Round(0)); got != d+time.Second {
			t.Errorf("Suspend(%v): wall difference %v, want %v", d, got, d+time.Second)
		}
	}
}
