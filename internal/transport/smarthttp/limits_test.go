package smarthttp

import (
	"testing"
	"time"
)

// The other tests lower these limits, so this one pins the values that
// Spec 8 sets.
func TestLimits(t *testing.T) {
	if maxPush != 2<<30 {
		t.Errorf("maxPush %d, want 2 GiB", maxPush)
	}
	if readIdle != 60*time.Second {
		t.Errorf("readIdle %v, want 60s", readIdle)
	}
	if pushWait != 30*time.Second {
		t.Errorf("pushWait %v, want 30s", pushWait)
	}
}
