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
		ok, err := authz.DenyAll.Check(t.Context(), p, "A1", act, authz.Resource{Org: "acme", Repo: "app"})
		if ok || err != nil {
			t.Errorf("action %d: got %v, %v, want a denial", act, ok, err)
		}
	}
}

func TestFunc(t *testing.T) {
	var got authz.Resource
	var account string
	f := authz.Func(func(_ context.Context, p authn.Principal, accountID string, act authz.Action, res authz.Resource) (bool, error) {
		got, account = res, accountID
		return p.Subject == "alice" && act == authz.Write, nil
	})
	res := authz.Resource{Org: "acme", Repo: "app", OrgID: "O1", RepoID: "R1"}
	for _, want := range []string{"A1", ""} {
		if ok, _ := f.Check(t.Context(), authn.Principal{Subject: "alice"}, want, authz.Write, res); !ok || got != res || account != want {
			t.Errorf("got %v for account %q on %+v, want true for %q on %+v", ok, account, got, want, res)
		}
	}
	if ok, _ := f.Check(t.Context(), authn.Principal{Subject: "bob"}, "A1", authz.Write, res); ok {
		t.Error("Func ignored the function's denial")
	}
}
