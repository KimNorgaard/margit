package pulls

import (
	"regexp"
	"testing"
	"time"
)

func TestNewID(t *testing.T) {
	// The form that the tables require.
	form := regexp.MustCompile(`^[0-7][0-9A-HJKMNP-TV-Z]{25}$`)
	for ms, want := range map[int64]string{
		0:             "0000000000",
		1469918176385: "01ARYZ6S41",
		1<<48 - 1:     "7ZZZZZZZZZ",
	} {
		at := time.UnixMilli(ms)
		a, b := newID(at), newID(at)
		if !form.MatchString(a) || a[:10] != want {
			t.Errorf("%d ms: got %q, want a ULID that starts with %s", ms, a, want)
		}
		if a == b {
			t.Errorf("%d ms: got %q twice", ms, a)
		}
	}
}
