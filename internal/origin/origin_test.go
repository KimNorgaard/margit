package origin_test

import (
	"errors"
	"net/url"
	"strings"
	"testing"
	"unicode"

	"github.com/KimNorgaard/margit/internal/origin"
)

func TestParse(t *testing.T) {
	longest := strings.Repeat(strings.Repeat("a", 63)+".", 3) + strings.Repeat("a", 61)
	for in, want := range map[string]string{
		"https://git.example.com":                  "https://git.example.com",
		"HTTPS://Git.Example.com:443/":             "https://git.example.com",
		"https://git.example.com:":                 "https://git.example.com",
		"https://git.example.com:00443":            "https://git.example.com",
		"https://git.example.com:08443":            "https://git.example.com:8443",
		"https://git.example.com:65535":            "https://git.example.com:65535",
		"https://git.example.com.":                 "https://git.example.com.",
		"https://localhost":                        "https://localhost",
		"https://my_git.example.com":               "https://my_git.example.com",
		"https://xn--Bcher-kva.example":            "https://xn--bcher-kva.example",
		"https://r3---x.example":                   "https://r3---x.example",
		"https://1.2.3.example":                    "https://1.2.3.example",
		"https://0xg":                              "https://0xg",
		"https://" + longest:                       "https://" + longest,
		"https://192.0.2.1:443":                    "https://192.0.2.1",
		"https://192.0.2.1.":                       "https://192.0.2.1",
		"https://[::1]:443":                        "https://[::1]",
		"https://[2001:0DB8:0:0:0:0:0:1]:8443":     "https://[2001:db8::1]:8443",
		"https://[2001:db8:0:0:1:0:0:1]":           "https://[2001:db8::1:0:0:1]",
		"https://[2001:db8:0:1:1:1:1:1]":           "https://[2001:db8:0:1:1:1:1:1]",
		"https://[::ffff:192.0.2.1]":               "https://[::ffff:c000:201]",
		"https://[0:0:0:0:0:ffff:0a00:0001]:08443": "https://[::ffff:a00:1]:8443",
	} {
		got, err := origin.Parse(in)
		if err != nil || got.String() != want {
			t.Errorf("%s: %q, %v, want %q", in, got, err, want)
			continue
		}
		if again, err := origin.Parse(want); err != nil || again != got {
			t.Errorf("%s: parsed again: %q, %v", want, again, err)
		}
	}
}

func TestParseRefused(t *testing.T) {
	for want, values := range map[error][]string{
		origin.ErrInvalid: {
			"", "git.example.com", "://", "https://", "https://:443", "https:git.example.com", "http://git.example.com",
			"https://u@git.example.com", "https://git.example.com/git", "https://git.example.com//", "https://git.example.com?",
			"https://git.example.com?x=1", "https://git.example.com#", "https://git.example.com:x", "https://git.example.com:-1",
			"https://git.example.com:0", "https://git.example.com:65536", "https://git.example.com:18446744073709552059",
			"https://git example.com", "https://[::1", "https://[1.2.3.4]",
		},
		origin.ErrHost: {
			// Browsers read each of these as an address.
			"https://192.0.2.001", "https://192.0.2.01", "https://0300.0.2.1", "https://192.0.513",
			"https://3221225985", "https://0xc0000201", "https://0XC0.0.2.1", "https://192.0.2.0x1", "https://192.0.2.0x", "https://127.1",
			// Browsers refuse these.
			"https://256.0.0.1", "https://1.2.3.4.5", "https://git.example.09", "https://[fe80::1%25en0]",
			"https://bücher.example", "https://b%C3%BCcher.example",
			// Unicode lower case turns U+0130 into i and U+212A into k.
			"https://\u0130.example", "https://g\u0130t.example.com:8443", "https://%C4%B0.example", "https://\u212a.example", "https://%E2%84%AA.example",
			"https://\xff.example", "https://[::1%25\u0130]", "https://１92.0.2.1", "https://a<b", "https://a,b", "https://.", "https://git..example.com",
			"https://git.example.com..", "https://-git.example.com", "https://xn--git-.example.com", "https://xn--",
			"https://" + strings.Repeat("a", 64) + ".example", "https://" + strings.Repeat("a.", 127) + "a",
		},
	} {
		for _, in := range values {
			if got, err := origin.Parse(in); !errors.Is(err, want) || got != (origin.Origin{}) {
				t.Errorf("%s: %q, %v, want %v", in, got, err, want)
			}
		}
	}
}

// FuzzParse checks that an accepted value is ASCII, that its host changes only in case
// unless it is an IPv6 address, and that the written form is stable.
func FuzzParse(f *testing.F) {
	for _, s := range []string{
		"https://git.example.com", "HTTPS://Git.Example.com.:08443/", "https://xn--Bcher-kva.example", "https://my_git.example.com:",
		"https://192.0.2.1.", "https://192.0.2.001", "https://0xc0000201", "https://192.0.513",
		"https://[2001:0DB8:0:0:0:0:0:1]:443", "https://[::ffff:192.0.2.1]", "https://[fe80::1%25en0]",
		"https://\u0130.example", "https://%C4%B0.example", "https://\u212a.example", "https://b\u00fccher.example", "https://\xff.example",
		"https://u@git.example.com", "https://git.example.com/git", "https://git.example.com?", "https://git.example.com#", "https://git.example.com:0", "",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		o, err := origin.Parse(s)
		if err != nil {
			if o != (origin.Origin{}) || !errors.Is(err, origin.ErrInvalid) && !errors.Is(err, origin.ErrHost) {
				t.Fatalf("%q: %q, %v", s, o, err)
			}
			return
		}
		if strings.ContainsFunc(s, func(r rune) bool { return r > unicode.MaxASCII || r == '%' }) {
			t.Fatalf("%q: accepted as %q", s, o)
		}
		out := o.String()
		u, err := url.Parse(out)
		if err != nil {
			t.Fatalf("%q: %q: %v", s, out, err)
		}

		// The written form of an IPv4 address has no final dot, so a prefix is enough.
		if !strings.HasPrefix(u.Host, "[") && !strings.HasPrefix(strings.ToLower(s), "https://"+u.Hostname()) {
			t.Fatalf("%q: written with another host, %q", s, out)
		}
		if again, err := origin.Parse(out); err != nil || again != o || again.String() != out || !again.SameHost(o) {
			t.Fatalf("%q: %q parsed again: %q, %v", s, out, again, err)
		}
	})
}

func TestSameHost(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"https://git.example.com", "https://GIT.example.com.:8443", true},
		{"https://192.0.2.1", "https://192.0.2.1.:8443", true},
		{"https://[::1]", "https://[0:0:0:0:0:0:0:1]:8443", true},
		{"https://[::ffff:192.0.2.1]", "https://[::ffff:c000:201]", true},
		{"https://git.example.com", "https://forge.example.com", false},
		{"https://git.example.com", "https://example.com", false},
		{"https://192.0.2.1", "https://192.0.2.10", false},
	} {
		a, err := origin.Parse(tc.a)
		if err != nil {
			t.Fatal(err)
		}
		b, err := origin.Parse(tc.b)
		if err != nil {
			t.Fatal(err)
		}
		if a.SameHost(b) != tc.want || b.SameHost(a) != tc.want {
			t.Errorf("%s and %s: want %v", tc.a, tc.b, tc.want)
		}
	}
}
