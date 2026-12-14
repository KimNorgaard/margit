package main

import (
	"testing"
	"time"
)

// FuzzDecodeToken checks that a decoded token has a subject and an expiry
// that formats as a time.
func FuzzDecodeToken(f *testing.F) {
	t := &testing.T{}
	f.Add(testToken(t, "user:alice", time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC), "acme/*:read"))
	f.Add(testToken(t, "user:alice", time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)))
	for _, seed := range []string{"", "mgt_", "mgt_AA", "mgt_!!", "mgt_a\nb", "ghp_x"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, tok string) {
		c, err := decodeToken(tok)
		if err != nil {
			return
		}
		if c.GetSubject() == "" {
			t.Fatalf("decodeToken(%q): no subject", tok)
		}
		if _, err := c.GetExpiresAt().AsTime().MarshalText(); err != nil {
			t.Fatalf("decodeToken(%q): expiry %v: %v", tok, c.GetExpiresAt(), err)
		}
	})
}
