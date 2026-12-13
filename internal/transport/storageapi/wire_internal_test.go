package storageapi

import (
	"testing"
	"time"
)

// TestUTC checks that a time from a pod in another zone is written in UTC,
// so every API time ends in Z.
func TestUTC(t *testing.T) {
	in := time.Date(2026, 1, 2, 3, 4, 5, 0, time.FixedZone("x", 2*60*60))
	if got := utc(in); got.Location() != time.UTC || !got.Equal(in) {
		t.Errorf("utc(%v) = %v", in, got)
	}
	if timestamp(nil) != nil {
		t.Error("an unset time isn't null")
	}
}
