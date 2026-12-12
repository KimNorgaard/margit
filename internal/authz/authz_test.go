package authz_test

import (
	"context"
	"testing"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz"
)

func TestDenyAll(t *testing.T) {
	p := authn.Principal{Subject: "alice", Scopes: []string{"acme/app:write"}}
	for _, act := range []authz.Action{0, authz.Read, authz.Write} {
		ok, err := authz.DenyAll.Check(t.Context(), p, act, authz.Resource{Org: "acme", Repo: "app"})
		if ok || err != nil {
			t.Errorf("action %d: got %v, %v, want a denial", act, ok, err)
		}
	}
}

func TestFunc(t *testing.T) {
	var got authz.Resource
	f := authz.Func(func(_ context.Context, p authn.Principal, act authz.Action, res authz.Resource) (bool, error) {
		got = res
		return p.Subject == "alice" && act == authz.Write, nil
	})
	res := authz.Resource{Org: "acme", Repo: "app"}
	if ok, _ := f.Check(t.Context(), authn.Principal{Subject: "alice"}, authz.Write, res); !ok || got != res {
		t.Errorf("got %v for %+v, want true for %+v", ok, got, res)
	}
	if ok, _ := f.Check(t.Context(), authn.Principal{Subject: "bob"}, authz.Write, res); ok {
		t.Error("Func ignored the function's denial")
	}
}
