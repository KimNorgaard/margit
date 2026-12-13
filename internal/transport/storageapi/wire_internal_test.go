package storageapi

import (
	"testing"
	"time"
)

// TestTimeString checks the format protojson gave a Timestamp: UTC, with 0,
// 3, 6 or 9 fraction digits.
func TestTimeString(t *testing.T) {
	zone := time.FixedZone("x", 2*60*60)
	for ns, want := range map[int]string{
		0:           "2026-01-02T01:04:05Z",
		120_000_000: "2026-01-02T01:04:05.120Z",
		120_400_000: "2026-01-02T01:04:05.120400Z",
		120_400_001: "2026-01-02T01:04:05.120400001Z",
	} {
		if got := *timeString(time.Date(2026, 1, 2, 3, 4, 5, ns, zone)); got != want {
			t.Errorf("%d ns: %s, want %s", ns, got, want)
		}
	}
	if timestamp(nil) != nil {
		t.Error("an unset time isn't null")
	}
}

// TestParseTTL checks protojson's duration grammar. A malformed duration is
// not ok, and one the token check refuses parses as 0.
func TestParseTTL(t *testing.T) {
	for s, want := range map[string]time.Duration{
		"3600s": time.Hour, "1.5s": 1500 * time.Millisecond, "-1s": -time.Second, "+2s": 2 * time.Second, "0s": 0,
		"99999999999s": 0, "315576000000s": 0, ".s": 0,
	} {
		if got, ok := parseTTL(s); !ok || got != want {
			t.Errorf("%q: %v, %v, want %v", s, got, ok, want)
		}
	}
	for _, s := range []string{"", "1h", "60", "s", "-s", "01s", "315576000001s", "-315576000001s", "99999999999999999999s", "1.0000000001s", " 1s", "1e3s"} {
		if _, ok := parseTTL(s); ok {
			t.Errorf("%q: ok", s)
		}
	}
}
