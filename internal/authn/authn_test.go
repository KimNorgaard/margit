package authn_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/KimNorgaard/margit/internal/authn"
)

func TestAnonymous(t *testing.T) {
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
	p, account, err := authn.Anonymous.Authenticate(r)
	if err != nil || !p.Anonymous() || account != "" {
		t.Fatalf("no header: got %+v, %q, %v, want the anonymous principal without an account", p, account, err)
	}
	for _, v := range []string{"Basic eDp5", "Bearer t", ""} {
		r.Header.Set("Authorization", v)
		if _, _, err := authn.Anonymous.Authenticate(r); !errors.Is(err, authn.ErrUnauthenticated) {
			t.Errorf("Authorization %q: got %v, want ErrUnauthenticated", v, err)
		}
	}
}

func TestPrincipalAnonymous(t *testing.T) {
	if !(authn.Principal{Scopes: []string{"acme/*:read"}}).Anonymous() {
		t.Error("a principal without a subject isn't anonymous")
	}
	if (authn.Principal{Subject: "alice"}).Anonymous() {
		t.Error("a principal with a subject is anonymous")
	}
}
