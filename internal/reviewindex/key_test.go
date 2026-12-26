package reviewindex_test

import (
	"bytes"
	"crypto/sha512"
	"errors"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/reviewindex"
)

const (
	oid = "0123456789abcdef0123456789abcdef01234567"
	idA = "01ARYZ6S41TSV4RRFFQ69G5FAV"
	idB = "01ARYZ6S41TSV4RRFFQ69G5FAW"
	idC = "7ZZZZZZZZZZZZZZZZZZZZZZZZZ"
)

// result holds what a constructor returned.
type result struct {
	key []byte
	err error
}

func made(key []byte, err error) result { return result{key, err} }

func TestKeys(t *testing.T) {
	ref := sha512.Sum384([]byte("refs/heads/main"))
	check := sha512.Sum384([]byte("ci/build\x00serviceaccount:ci"))
	client := strings.Repeat("z", 64)
	for name, tt := range map[string]struct {
		got  result
		want string
	}{
		"introducer":        {made(reviewindex.IntroducerKey(oid, idA)), "\x01" + oid + idA},
		"unattributed":      {made(reviewindex.IntroducerKey(oid, reviewindex.Unattributed)), "\x01" + oid + "unattributed"},
		"ref":               {made(reviewindex.RefKey([]byte("refs/heads/main"))), "\x02" + string(ref[:])},
		"pull request":      {made(reviewindex.PullRequestKey(idA)), "\x03" + idA},
		"version":           {made(reviewindex.VersionKey(idA, idB)), "\x04" + idA + idB},
		"approval":          {made(reviewindex.ApprovalKey(idA, idB, idC)), "\x05" + idA + idB + idC},
		"withdrawal":        {made(reviewindex.WithdrawalKey(idA, idB, idC)), "\x06" + idA + idB + idC},
		"account operation": {made(reviewindex.AccountOperationKey(idA, idB)), "\x07" + idA + idB},
		"forge operation":   {made(reviewindex.ForgeOperationKey("forge-1", idA)), "\x08forge-1\x00" + idA},
		"shortest client":   {made(reviewindex.ForgeOperationKey("-", idA)), "\x08-\x00" + idA},
		"check result":      {made(reviewindex.CheckResultKey(oid, "ci/build", "serviceaccount:ci")), "\x09" + oid + string(check[:])},
		"longest client":    {made(reviewindex.ForgeOperationKey(client, idA)), "\x08" + client + "\x00" + idA},
	} {
		if tt.got.err != nil || string(tt.got.key) != tt.want {
			t.Errorf("%s: got %q, %v, want %q", name, tt.got.key, tt.got.err, tt.want)
			continue
		}
		if err := reviewindex.CheckKey(tt.got.key); err != nil {
			t.Errorf("%s: CheckKey = %v", name, err)
		}
	}
}

func TestIsIntroducerKey(t *testing.T) {
	for key, want := range map[string]bool{
		"\x01" + oid + idA:            true,
		"\x01" + oid + "unattributed": true,
		"":                            false,
		"\x00" + oid + idA:            false,
		"\x02" + oid + idA:            false,
		"1" + oid + idA:               false,
	} {
		if got := reviewindex.IsIntroducerKey([]byte(key)); got != want {
			t.Errorf("IsIntroducerKey(%q) = %t, want %t", key, got, want)
		}
	}
}

func TestInvalidParts(t *testing.T) {
	for name, got := range map[string]result{
		"empty OID":           made(reviewindex.IntroducerKey("", idA)),
		"zero OID":            made(reviewindex.IntroducerKey(strings.Repeat("0", 40), idA)),
		"uppercase OID":       made(reviewindex.IntroducerKey(strings.ToUpper(oid), idA)),
		"SHA-256 OID":         made(reviewindex.IntroducerKey(strings.Repeat("a", 64), idA)),
		"empty account":       made(reviewindex.IntroducerKey(oid, "")),
		"uppercase literal":   made(reviewindex.IntroducerKey(oid, "UNATTRIBUTED")),
		"longer literal":      made(reviewindex.IntroducerKey(oid, "unattributed\x00")),
		"shifted introducer":  made(reviewindex.IntroducerKey(oid+idA[:1], idA[1:])),
		"ref outside refs/":   made(reviewindex.RefKey([]byte("HEAD"))),
		"bad ref":             made(reviewindex.RefKey([]byte("refs/heads/a..b"))),
		"lowercase ID":        made(reviewindex.PullRequestKey(strings.ToLower(idA))),
		"overflowing ID":      made(reviewindex.PullRequestKey("8" + idA[1:])),
		"literal as ID":       made(reviewindex.PullRequestKey(reviewindex.Unattributed)),
		"shifted version":     made(reviewindex.VersionKey(idA+idB[:1], idB[1:])),
		"joined version":      made(reviewindex.VersionKey(idA+idB, "")),
		"literal reviewer":    made(reviewindex.ApprovalKey(idA, idB, reviewindex.Unattributed)),
		"shifted approval":    made(reviewindex.ApprovalKey(idA, idB+idC[:1], idC[1:])),
		"shifted withdrawal":  made(reviewindex.WithdrawalKey(idA[:25], idA[25:]+idB, idC)),
		"literal caller":      made(reviewindex.AccountOperationKey(reviewindex.Unattributed, idA)),
		"empty operation":     made(reviewindex.AccountOperationKey(idA, "")),
		"empty client":        made(reviewindex.ForgeOperationKey("", idA)),
		"long client":         made(reviewindex.ForgeOperationKey(strings.Repeat("a", 65), idA)),
		"uppercase client":    made(reviewindex.ForgeOperationKey("Forge", idA)),
		"zero byte in client": made(reviewindex.ForgeOperationKey("a\x00b", idA)),
		"non-ASCII client":    made(reviewindex.ForgeOperationKey("forgé", idA)),
		"bad forge operation": made(reviewindex.ForgeOperationKey("forge", idA[:25])),
		"zero check OID":      made(reviewindex.CheckResultKey(strings.Repeat("0", 40), "ci", "serviceaccount:ci")),
		"empty context":       made(reviewindex.CheckResultKey(oid, "", "serviceaccount:ci")),
		"zero byte in check":  made(reviewindex.CheckResultKey(oid, "ci\x00", "serviceaccount:ci")),
		"context isn't UTF-8": made(reviewindex.CheckResultKey(oid, "\xff", "serviceaccount:ci")),
		"human reporter":      made(reviewindex.CheckResultKey(oid, "ci", subject("alice"))),
		"empty reporter":      made(reviewindex.CheckResultKey(oid, "ci", "")),
	} {
		if got.key != nil || !errors.Is(got.err, reviewindex.ErrKey) {
			t.Errorf("%s: got %q, %v, want ErrKey", name, got.key, got.err)
		}
	}
}

func TestValidClientID(t *testing.T) {
	for id, want := range map[string]bool{
		"forge-1": true, "-": true, strings.Repeat("z", 64): true,
		"": false, strings.Repeat("z", 65): false, "Forge": false, "a:b": false, "a\x00b": false, "forgé": false,
	} {
		if got := reviewindex.ValidClientID(id); got != want {
			t.Errorf("ValidClientID(%q) = %t, want %t", id, got, want)
		}
	}
}

func TestCheckKeyInvalid(t *testing.T) {
	for name, key := range map[string]string{
		"empty":                    "",
		"kind 0":                   "\x00" + idA,
		"kind 10":                  "\x0a" + idA,
		"ASCII kind":               "3" + idA,
		"introducer without parts": "\x01",
		"introducer without ID":    "\x01" + oid,
		"zero OID":                 "\x01" + strings.Repeat("0", 40) + idA,
		"uppercase OID":            "\x01" + strings.ToUpper(oid) + idA,
		"short literal":            "\x01" + oid + "unattribute",
		"literal and more":         "\x01" + oid + "unattributed" + idA,
		"ID and more":              "\x01" + oid + idA + "0",
		"short digest":             "\x02" + strings.Repeat("a", 47),
		"long digest":              "\x02" + strings.Repeat("a", 49),
		"hex digest":               "\x02" + strings.Repeat("a", 96),
		"short pull request":       "\x03" + idA[:25],
		"two pull requests":        "\x03" + idA + idB,
		"version without ID":       "\x04" + idA,
		"lowercase version":        "\x04" + idA + strings.ToLower(idB),
		"overflowing version":      "\x04" + idA + "8" + idB[1:],
		"separated version":        "\x04" + idA + "\x00" + idB,
		"approval of two parts":    "\x05" + idA + idB,
		"withdrawal of four parts": "\x06" + idA + idB + idC + idA,
		"operation of three parts": "\x07" + idA + idB + idC,
		"no zero byte":             "\x08forge" + idA,
		"two zero bytes":           "\x08forge\x00\x00" + idA,
		"empty client":             "\x08\x00" + idA,
		"long client":              "\x08" + strings.Repeat("a", 65) + "\x00" + idA,
		"uppercase client":         "\x08Forge\x00" + idA,
		"no operation":             "\x08forge\x00",
		"operation and more":       "\x08forge\x00" + idA + "\x00",
		"check without digest":     "\x09" + oid,
		"short check digest":       "\x09" + oid + strings.Repeat("a", 47),
		"long check digest":        "\x09" + oid + strings.Repeat("a", 49),
		"check with a zero OID":    "\x09" + strings.Repeat("0", 40) + strings.Repeat("a", 48),
		"check, uppercase OID":     "\x09" + strings.ToUpper(oid) + strings.Repeat("a", 48),
	} {
		if err := reviewindex.CheckKey([]byte(key)); !errors.Is(err, reviewindex.ErrKey) {
			t.Errorf("%s: CheckKey(%q) = %v, want ErrKey", name, key, err)
		}
	}
}

// Errors must neither repeat the rejected bytes nor grow with them.
func TestErrorsOmitInput(t *testing.T) {
	const secret = "S3CRET"
	long := strings.Repeat(secret, 1<<12)
	for name, err := range map[string]error{
		"OID":              made(reviewindex.IntroducerKey(long, idA)).err,
		"account":          made(reviewindex.IntroducerKey(oid, long)).err,
		"ref prefix":       made(reviewindex.RefKey([]byte(long))).err,
		"ref rule":         made(reviewindex.RefKey([]byte("refs/heads/" + long + ".."))).err,
		"pull request":     made(reviewindex.PullRequestKey(long)).err,
		"reviewer":         made(reviewindex.ApprovalKey(idA, idB, long)).err,
		"client":           made(reviewindex.ForgeOperationKey(long, idA)).err,
		"check context":    made(reviewindex.CheckResultKey(oid, long, "serviceaccount:ci")).err,
		"check reporter":   made(reviewindex.CheckResultKey(oid, "ci", long)).err,
		"operation":        made(reviewindex.ForgeOperationKey("forge", long)).err,
		"oversized key":    reviewindex.CheckKey([]byte("\x05" + long)),
		"malformed key":    reviewindex.CheckKey([]byte("\x05" + idA + idB + secret)),
		"unknown key kind": reviewindex.CheckKey([]byte("\x0a" + secret)),
	} {
		if !errors.Is(err, reviewindex.ErrKey) {
			t.Errorf("%s: got %v, want ErrKey", name, err)
			continue
		}
		if msg := err.Error(); len(msg) > 100 || strings.Contains(msg, secret) || strings.Contains(msg, idA) {
			t.Errorf("%s: error of %d bytes repeats its input or has no bound: %.200s", name, len(msg), msg)
		}
	}
}

// An oversized key must be refused before any of it is copied.
func TestCheckKeyOversizedAllocs(t *testing.T) {
	key := []byte("\x01" + oid + strings.Repeat("a", 1<<20))
	got := testing.Benchmark(func(b *testing.B) {
		b.Helper()
		for b.Loop() {
			_ = reviewindex.CheckKey(key)
		}
	}).AllocedBytesPerOp()
	if got > 1024 {
		t.Errorf("CheckKey allocated %d bytes for a key of %d", got, len(key))
	}
}

// Ref names have no length limit, because a manifest can hold any that git accepts.
func TestRefKeyLongName(t *testing.T) {
	ref := []byte("refs/heads/" + strings.Repeat("a", 1<<16))
	sum := sha512.Sum384(ref)
	if key, err := reviewindex.RefKey(ref); err != nil || string(key) != "\x02"+string(sum[:]) {
		t.Errorf("RefKey of %d bytes = %q, %v", len(ref), key, err)
	}
}

// rebuild splits a valid key without a digest at the offsets in Spec 4 and
// passes the parts to the constructor of its kind.
func rebuild(key []byte) result {
	s := string(key[1:])
	switch key[0] {
	case 1:
		return made(reviewindex.IntroducerKey(s[:40], s[40:]))
	case 3:
		return made(reviewindex.PullRequestKey(s))
	case 4:
		return made(reviewindex.VersionKey(s[:26], s[26:]))
	case 5:
		return made(reviewindex.ApprovalKey(s[:26], s[26:52], s[52:]))
	case 6:
		return made(reviewindex.WithdrawalKey(s[:26], s[26:52], s[52:]))
	case 7:
		return made(reviewindex.AccountOperationKey(s[:26], s[26:]))
	default:
		client, operation, _ := strings.Cut(s, "\x00")
		return made(reviewindex.ForgeOperationKey(client, operation))
	}
}

func FuzzCheckKey(f *testing.F) {
	for _, key := range []string{
		"",
		"\x01" + oid + idA,
		"\x01" + oid + "unattributed",
		"\x02" + strings.Repeat("\x00", 48),
		"\x03" + idA,
		"\x04" + idA + idB,
		"\x05" + idA + idB + idC,
		"\x06" + idA + idB + idC,
		"\x07" + idA + idB,
		"\x08forge-1\x00" + idA,
		"\x09" + oid + strings.Repeat("\x00", 48),
		"\x0a" + idA,
	} {
		f.Add([]byte(key))
	}
	f.Fuzz(func(t *testing.T, key []byte) {
		if err := reviewindex.CheckKey(key); err != nil {
			if !errors.Is(err, reviewindex.ErrKey) {
				t.Fatalf("CheckKey(%q) = %v, want ErrKey", key, err)
			}
			return
		}
		if len(key) > 92 {
			t.Fatalf("CheckKey accepted %d bytes", len(key))
		}
		if key[0] == 2 || key[0] == 9 {
			return
		}
		if got := rebuild(key); got.err != nil || !bytes.Equal(got.key, key) {
			t.Fatalf("rebuilt %q as %q, %v", key, got.key, got.err)
		}
	})
}

// Moving bytes from one value to the next must not give the same key.
func FuzzSplit(f *testing.F) {
	f.Add(oid+idA, 40)
	f.Add(oid+idA, 41)
	f.Add(oid+reviewindex.Unattributed, 40)
	f.Add(idA+idB, 26)
	f.Add(idA+idB, 25)
	f.Add("forge"+idA, 5)
	f.Add("a\x00"+idA, 2)
	f.Fuzz(func(t *testing.T, s string, at int) {
		if at < 0 || at > len(s) {
			return
		}
		a, b := s[:at], s[at:]
		for name, tt := range map[string]struct {
			got   result
			split bool
		}{
			"introducer":        {made(reviewindex.IntroducerKey(a, b)), at == 40},
			"version":           {made(reviewindex.VersionKey(a, b)), at == 26},
			"account operation": {made(reviewindex.AccountOperationKey(a, b)), at == 26},
			"forge operation":   {made(reviewindex.ForgeOperationKey(a, b)), len(b) == 26 && !strings.Contains(a, "\x00")},
		} {
			if tt.got.err != nil {
				continue
			}
			if !tt.split {
				t.Fatalf("%s accepted %q and %q", name, a, b)
			}
			if err := reviewindex.CheckKey(tt.got.key); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		}
	})
}
