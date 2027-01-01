package pushcert_test

import (
	"bytes"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/authn/token"
	"github.com/KimNorgaard/margit/internal/transport/pushcert"
)

func TestSSHNonce(t *testing.T) {
	n := pushcert.SSHNonce()
	b, err := base64.RawURLEncoding.Strict().DecodeString(n)
	if err != nil || len(b) != 32 || pushcert.SSHNonce() == n {
		t.Fatal("missing or reused SSH challenge")
	}
}

func TestHTTPNonce(t *testing.T) {
	seed := bytes.Repeat([]byte("x"), 48)
	repo, acct := strings.Repeat("1", 26), strings.Repeat("2", 26)
	now := time.Unix(1700000000, 0)
	const want = "AAAAAGVT8QCHSAtFONEN-qV-Qpq8v5QFJyhkyog7D0UaX4G9bd40PCNdvkoXZ7af3NsjEQZf3Zs"
	n := pushcert.HTTPNonce(seed, repo, acct, now)
	if n != want {
		t.Fatal("HTTP challenge wire format changed")
	}
	for offset, want := range map[time.Duration]bool{0: true, -token.MaxSkew: true, -token.MaxSkew - 1: false, 5 * time.Minute: true, 5*time.Minute + 1: false} {
		if pushcert.CheckHTTP(bytes.Clone(seed), repo, acct, n, now.Add(offset)) != want {
			t.Errorf("age %v: want %t", offset, want)
		}
	}
	for _, bad := range []string{"", n + "=", n[:74] + "t", n[:3] + "B" + n[4:], n[:20] + "_" + n[21:], n[:74] + "\n", strings.Repeat("_", 75)} {
		if pushcert.CheckHTTP(seed, repo, acct, bad, now) {
			t.Error("accepted invalid nonce")
		}
	}
	for _, c := range []struct {
		seed       []byte
		repo, acct string
	}{{nil, repo, acct}, {seed[:47], repo, acct}, {seed, "", acct}, {seed, repo, "bad"}} {
		if pushcert.HTTPNonce(c.seed, c.repo, c.acct, now) != "" || pushcert.CheckHTTP(c.seed, c.repo, c.acct, n, now) {
			t.Error("accepted invalid configuration")
		}
	}
	if pushcert.HTTPNonce(seed, repo, acct, time.Unix(-1, 0)) != "" || pushcert.CheckHTTP(seed, acct, repo, n, now) ||
		pushcert.CheckHTTP(seed, acct, acct, n, now) || pushcert.CheckHTTP(seed, repo, repo, n, now) || pushcert.CheckHTTP(make([]byte, 48), repo, acct, n, now) {
		t.Fatal("wrong time, seed or identity accepted")
	}
}
