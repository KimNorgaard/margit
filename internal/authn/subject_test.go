package authn_test

import (
	"testing"

	"github.com/KimNorgaard/margit/internal/authn"
)

func TestHumanSubject(t *testing.T) {
	for issuer, want := range map[string]string{
		"https://idp.example.com":  "oidc-6e2977ae82314db30124ba2850e1a8d5:alice",
		"https://idp.example.com/": "oidc-d36c3be4d3fed734f7d833ccbe7061d3:alice",
	} {
		if got := authn.HumanSubject(issuer, "alice"); got != want {
			t.Errorf("HumanSubject(%q) = %s, want %s", issuer, got, want)
		}
	}
}

func TestIsHuman(t *testing.T) {
	const issuerHex = "0123456789abcdef0123456789abcdef"
	for _, s := range []string{
		authn.HumanSubject("https://idp.example.com", "alice"),
		"oidc-" + issuerHex + ":a:b\nc",
		"oidc-" + issuerHex + ":\n",
	} {
		if !authn.IsHuman(s) {
			t.Errorf("%q isn't human", s)
		}
	}
	for _, s := range []string{
		"",
		"alice",
		"oidc:alice",
		"serviceaccount:ci",
		"oidc-" + issuerHex,
		"oidc-" + issuerHex + ":",
		"oidc-" + issuerHex[1:] + ":alice",
		"oidc-" + issuerHex + "0:alice",
		"oidc-0123456789ABCDEF0123456789ABCDEF:alice",
		" oidc-" + issuerHex + ":alice",
	} {
		if authn.IsHuman(s) {
			t.Errorf("%q is human", s)
		}
	}
}

func TestIsForgeActor(t *testing.T) {
	for s, want := range map[string]bool{
		"forge:":               true,
		"forge:web":            true,
		"":                     false,
		"forge":                false,
		"forge-web":            false,
		"Forge:web":            false,
		"xforge:web":           false,
		"serviceaccount:forge": false,
		"operator":             false,
		"pod:forge":            false,
		authn.HumanSubject("https://idp.example.com", "forge:web"): false,
	} {
		if got := authn.IsForgeActor(s); got != want {
			t.Errorf("IsForgeActor(%q) = %v, want %v", s, got, want)
		}
	}
}
