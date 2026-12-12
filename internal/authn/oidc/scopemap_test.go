package oidc

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func checkScope(s string) error {
	if !strings.HasSuffix(s, ":read") && !strings.HasSuffix(s, ":write") {
		return errors.New("bad scope")
	}
	return nil
}

func TestParseScopeMap(t *testing.T) {
	m, err := ParseScopeMap([]byte(`{"ops": ["acme/*:write", "acme/app:read"], "empty": []}`+"\n"), checkScope)
	if err != nil {
		t.Fatal(err)
	}
	if len(m) != 2 || !slices.Equal(m["ops"], []string{"acme/*:write", "acme/app:read"}) || m["empty"] == nil || len(m["empty"]) != 0 {
		t.Errorf("map %v", m)
	}
}

func TestParseScopeMapRefused(t *testing.T) {
	for name, in := range map[string]string{
		"empty":           ``,
		"null":            `null`,
		"array":           `[]`,
		"duplicate group": `{"ops": [], "ops": []}`,
		"empty group":     `{"": []}`,
		"null scopes":     `{"ops": null}`,
		"null scope":      `{"ops": [null]}`,
		"number scope":    `{"ops": [1]}`,
		"string scopes":   `{"ops": "acme/app:read"}`,
		"bad scope":       `{"ops": ["acme/app:admin"]}`,
		"trailing data":   `{"ops": []} {}`,
		"unclosed":        `{"ops": []`,
		"nested":          `{"ops": [["acme/app:read"]]}`,
	} {
		if _, err := ParseScopeMap([]byte(in), checkScope); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
}

func TestCheckAlgorithms(t *testing.T) {
	if err := CheckAlgorithms(DefaultAlgorithms); err != nil {
		t.Errorf("default: %v", err)
	}
	if slices.Contains(DefaultAlgorithms, "ES256") || slices.Contains(DefaultAlgorithms, "EdDSA") {
		t.Error("the default holds ES256 or EdDSA")
	}
	for _, algs := range [][]string{nil, {}, {"none"}, {"HS256"}, {"RS256", "rs384"}, {""}} {
		if err := CheckAlgorithms(algs); err == nil {
			t.Errorf("%q: accepted", algs)
		}
	}
}

func FuzzParseScopeMap(f *testing.F) {
	f.Add([]byte(`{"ops": ["acme/*:write"]}`))
	f.Add([]byte(`{"a": [], "a": []}`))
	f.Add([]byte(`null`))
	f.Fuzz(func(t *testing.T, b []byte) {
		m, err := ParseScopeMap(b, checkScope)
		if err != nil {
			return
		}
		for g, scopes := range m {
			if g == "" || scopes == nil {
				t.Fatalf("group %q scopes %v", g, scopes)
			}
			for _, s := range scopes {
				if checkScope(s) != nil {
					t.Fatalf("scope %q", s)
				}
			}
		}
	})
}
