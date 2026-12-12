package ulid_test

import (
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/ulid"
)

// The timestamp example from the ULID specification.
func TestTimestamp(t *testing.T) {
	got := ulid.New(time.UnixMilli(1469918176385))
	if !strings.HasPrefix(got, "01ARYZ6S41") {
		t.Fatalf("New = %s, want prefix 01ARYZ6S41", got)
	}
}

func TestFormat(t *testing.T) {
	seen := map[string]bool{}
	now := time.Now()
	for range 1000 {
		u := ulid.New(now)
		if len(u) != 26 {
			t.Fatalf("len(%s) = %d, want 26", u, len(u))
		}
		if i := strings.IndexFunc(u, func(r rune) bool {
			return !strings.ContainsRune("0123456789ABCDEFGHJKMNPQRSTVWXYZ", r)
		}); i >= 0 {
			t.Fatalf("%s has a character outside Crockford base32 at %d", u, i)
		}
		if seen[u] {
			t.Fatalf("duplicate ULID %s", u)
		}
		seen[u] = true
	}
}

func TestOrder(t *testing.T) {
	t0 := time.UnixMilli(1_700_000_000_000)
	a, b := ulid.New(t0), ulid.New(t0.Add(time.Millisecond))
	if a >= b {
		t.Fatalf("New(t) = %s is not before New(t+1ms) = %s", a, b)
	}
}

func TestValid(t *testing.T) {
	if u := ulid.New(time.Now()); !ulid.Valid(u) {
		t.Errorf("Valid(%s) = false for a new ULID", u)
	}
	for _, s := range []string{
		"",
		"01ARYZ6S41TSV4RRFFQ69G5FA",   // 25 characters
		"01ARYZ6S41TSV4RRFFQ69G5FAVX", // 27 characters
		"01ARYZ6S41TSV4RRFFQ69G5FAI",  // I isn't in the alphabet
		"01arYZ6S41TSV4RRFFQ69G5FAV",  // lowercase
		"81ARYZ6S41TSV4RRFFQ69G5FAV",  // overflows 128 bits
		"01ARYZ6S41TSV4RRFFQ69G5F/V",
	} {
		if ulid.Valid(s) {
			t.Errorf("Valid(%q) = true", s)
		}
	}
	if !ulid.Valid("7ZZZZZZZZZZZZZZZZZZZZZZZZZ") {
		t.Error("Valid of the largest ULID = false")
	}
}

func TestTime(t *testing.T) {
	// The example from the ULID specification.
	if got := ulid.Time("01ARYZ6S41TSV4RRFFQ69G5FAV"); got.UnixMilli() != 1469918176385 {
		t.Errorf("spec example: %d", got.UnixMilli())
	}
	for _, at := range []time.Time{time.UnixMilli(0), time.UnixMilli(1), time.Date(2026, 12, 12, 12, 0, 0, 123456789, time.UTC), time.UnixMilli(1<<48 - 1)} {
		if got, want := ulid.Time(ulid.New(at)), at.Truncate(time.Millisecond); !got.Equal(want) {
			t.Errorf("Time(New(%v)) = %v, want %v", at, got, want)
		}
	}
}
