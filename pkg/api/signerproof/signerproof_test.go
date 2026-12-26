package signerproof_test

import (
	"errors"
	"testing"

	"github.com/KimNorgaard/margit/pkg/api/signerproof"
)

func TestMessage(t *testing.T) {
	const id = "01JF000000000000000000000A"
	for server, want := range map[string]string{
		"https://git.example.com":           "https://git.example.com",
		"HTTPS://Git.Example.COM/":          "https://git.example.com",
		"https://git.example.com:443":       "https://git.example.com",
		"https://git.example.com:":          "https://git.example.com",
		"https://git.example.com:4433":      "https://git.example.com:4433",
		"http://localhost:80":               "http://localhost",
		"http://localhost:443":              "http://localhost:443",
		"https://[2001:DB8::443]":           "https://[2001:db8::443]",
		"https://[2001:db8::1]:443":         "https://[2001:db8::1]",
		"":                                  "",
		"git.example.com":                   "",
		"https://":                          "",
		"https://git.example.com/a":         "",
		"https://git.example.com?a":         "",
		"https://git.example.com#a":         "",
		"https://alice@git.example.com":     "",
		"https://git.example.com/\nhttps:/": "",
	} {
		got, err := signerproof.Message(server, id)
		if want == "" {
			if !errors.Is(err, signerproof.ErrServer) {
				t.Errorf("%q: got %q, %v, want ErrServer", server, got, err)
			}
			continue
		}
		if want = "margit-signer-key-v1\n" + want + "\n" + id + "\n"; err != nil || string(got) != want {
			t.Errorf("%q: got %q, %v, want %q", server, got, err, want)
		}
	}
}
