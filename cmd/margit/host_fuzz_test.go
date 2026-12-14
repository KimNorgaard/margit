package main

import (
	"net/url"
	"strings"
	"testing"
)

// FuzzNormalizeHost checks that a key is a valid URL, normalizes to itself,
// and uses http only for a loopback address.
func FuzzNormalizeHost(f *testing.F) {
	for _, seed := range []string{
		"git.example.com", "GIT.example.com:443", "https://git.example.com/", "http://127.0.0.1:8080",
		"http://[::1]:80", "https://[fe80::1%25en0]", "foo%25bar", "https://user@host", "http://10.0.0.1",
		"https://host?#", "localhost:0",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, v string) {
		key, err := normalizeHost(v)
		if err != nil {
			if !isUsage(err) {
				t.Fatalf("normalizeHost(%q): %v is not a usage error", v, err)
			}
			return
		}
		u, err := url.Parse(key)
		if err != nil {
			t.Fatalf("normalizeHost(%q) = %q, which doesn't parse: %v", v, key, err)
		}
		if again, err := normalizeHost(key); err != nil || again != key {
			t.Fatalf("normalizeHost(%q) = %q, then %q, %v", v, key, again, err)
		}
		if u.Scheme == schemeHTTP && !isLoopback(u.Hostname()) {
			t.Fatalf("normalizeHost(%q) = %q, http for a host that isn't loopback", v, key)
		}
		if strings.ToLower(key) != key {
			t.Fatalf("normalizeHost(%q) = %q, not lowercase", v, key)
		}
	})
}
