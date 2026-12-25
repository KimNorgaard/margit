package reviewers

import (
	"encoding/hex"
	"errors"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

// The database holds digests in this encoding, so a retry of an older request
// must produce the same one.
func TestDigestOf(t *testing.T) {
	for operation, want := range map[string]string{
		"list reviewer":     "d844be86869c5767f582bdeaf5219efe9606c82908da43c137c6ff86d6ac1b2e5383a8c74ed5481de05523c3790ef133",
		"withdraw reviewer": "e315b8b06d0f9911cf46bffdb7aa06f2f7a7dcbc66dcf1fb55b38f70c59cd691e91e3bcf526fd88f5ba8ec761d05cf16",
	} {
		if got := hex.EncodeToString(digestOf(operation, "value")); got != want {
			t.Errorf("%s: got %s, want %s", operation, got, want)
		}
	}
}

// The caller controls the length of the consent value, so refusing one must not
// take memory in proportion to it.
func TestOversizedConsentAllocation(t *testing.T) {
	r := Request{AccountID: "account", RepositoryID: "repo", Consent: strings.Repeat("A", 16<<20)}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	err := checkConsent([32]byte{1}, r)
	runtime.ReadMemStats(&after)
	if !errors.Is(err, ErrInvalid) {
		t.Errorf("got %v, want ErrInvalid", err)
	}
	if n := after.TotalAlloc - before.TotalAlloc; n > 1<<20 {
		t.Errorf("refusing %d bytes allocated %d", len(r.Consent), n)
	}
}

// FuzzCheckConsent checks that only the exact value is accepted, that any other
// 64 characters of base64url are stale, and that everything else is invalid.
func FuzzCheckConsent(f *testing.F) {
	key := [32]byte{1}
	const account, repository = "01JR0000000000000000000000", "01JR0000000000000000000001"
	valid := ConsentValue(key, account, repository)
	for _, seed := range []string{
		valid,
		ConsentValue([32]byte{2}, account, repository), ConsentValue(key, repository, account), strings.Repeat("A", 64),
		"", valid[1:], valid[:62] + "==", "+" + valid[1:], valid[:60] + "\r\n\r\n", valid[:63] + "\xff",
		valid + "\n", valid + "AAAA", strings.Repeat("A", 64<<10),
	} {
		f.Add(seed)
	}
	wellFormed := regexp.MustCompile(`^[A-Za-z0-9_-]{64}$`)
	f.Fuzz(func(t *testing.T, consent string) {
		want := ErrInvalid
		switch {
		case consent == valid:
			want = nil
		case wellFormed.MatchString(consent):
			want = ErrStaleConsent
		}
		err := checkConsent(key, Request{AccountID: account, RepositoryID: repository, Consent: consent})
		if !errors.Is(err, want) {
			t.Fatalf("%q: got %v, want %v", consent, err, want)
		}
	})
}
