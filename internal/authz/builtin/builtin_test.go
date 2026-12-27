package builtin_test

import (
	"testing"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/authz"
	"github.com/KimNorgaard/margit/internal/authz/builtin"
)

func TestCheck(t *testing.T) {
	private := authz.Resource{Org: "acme", Repo: "app"}
	public := authz.Resource{Org: "acme", Repo: "app", Public: true}
	org := authz.Resource{Org: "acme"}
	host := authz.Resource{}
	anonymous := authn.Principal{}
	alice := func(scopes ...string) authn.Principal {
		return authn.Principal{Subject: "alice", Scopes: scopes}
	}
	human := func(scopes ...string) authn.Principal {
		return authn.Principal{Subject: authn.HumanSubject("https://idp.example.com", "alice"), Scopes: scopes}
	}
	for _, tc := range []struct {
		name string
		p    authn.Principal
		act  authz.Action
		res  authz.Resource
		want bool
	}{
		{"anonymous reads public", anonymous, authz.Read, public, true},
		{"anonymous writes public", anonymous, authz.Write, public, false},
		{"anonymous reads private", anonymous, authz.Read, private, false},
		{"anonymous scopes grant nothing", authn.Principal{Scopes: []string{"acme/app:write"}}, authz.Write, private, false},
		{"no scopes reads public", alice(), authz.Read, public, true},
		{"no scopes reads private", alice(), authz.Read, private, false},
		{"read scope reads", alice("acme/app:read"), authz.Read, private, true},
		{"read scope writes", alice("acme/app:read"), authz.Write, private, false},
		{"write scope reads", alice("acme/app:write"), authz.Read, private, true},
		{"write scope writes", alice("acme/app:write"), authz.Write, private, true},
		{"write scope writes public", alice("acme/app:write"), authz.Write, public, true},
		{"wildcard reads", alice("acme/*:read"), authz.Read, private, true},
		{"wildcard writes", alice("acme/*:write"), authz.Write, private, true},
		{"second scope grants", alice("other/x:read", "acme/app:write"), authz.Write, private, true},
		{"other repository", alice("acme/web:write"), authz.Read, private, false},
		{"other organization", alice("other/app:write"), authz.Read, private, false},
		{"other organization's wildcard", alice("other/*:write"), authz.Read, private, false},
		{"organization wildcard", alice("*/*:write"), authz.Read, private, false},
		{"wildcard inside a name", alice("acme/a*:write"), authz.Read, private, false},
		{"prefix of a name", alice("acme/ap:write"), authz.Read, private, false},
		{"unknown scope action", alice("acme/app:owner"), authz.Read, private, false},
		{"extra colon", alice("acme/app:write:x"), authz.Write, private, false},
		{"no action", alice("acme/app"), authz.Read, private, false},
		{"no repository", alice("acme:write"), authz.Read, private, false},
		{"nested path", alice("acme/app/x:write"), authz.Read, private, false},
		{"uppercase", alice("ACME/app:write"), authz.Read, private, false},
		{"empty scope", alice(""), authz.Read, private, false},
		{"zero action", alice("acme/app:write"), 0, public, false},
		{"unknown action", alice("acme/app:admin", "host:admin"), authz.WriteSelf + 1, private, false},
		{"unknown action on host", alice("acme/app:admin", "host:admin"), authz.WriteSelf + 1, host, false},
		{"no scopes reads self", alice(), authz.ReadSelf, host, true},
		{"anonymous reads self", anonymous, authz.ReadSelf, host, false},
		{"anonymous with scopes reads self", authn.Principal{Scopes: []string{"host:admin"}}, authz.ReadSelf, host, false},
		{"self on organization", alice("acme/*:admin", "host:admin"), authz.ReadSelf, org, false},
		{"self on private repository", alice("acme/*:admin", "host:admin"), authz.ReadSelf, private, false},
		{"self on public repository", alice("acme/*:admin", "host:admin"), authz.ReadSelf, public, false},
		{"self on public host", alice(), authz.ReadSelf, authz.Resource{Public: true}, false},
		{"read scope writes self", human("acme/app:read"), authz.WriteSelf, host, false},
		{"write scope writes self", human("acme/app:read", "acme/app:write"), authz.WriteSelf, host, true},
		{"admin scope writes self", human("acme/*:admin"), authz.WriteSelf, host, true},
		{"host admin writes self", human("host:admin"), authz.WriteSelf, host, false},
		{"invalid scope writes self", human("acme:write"), authz.WriteSelf, host, false},
		{"no scopes writes self", human(), authz.WriteSelf, host, false},
		{"service account writes self", authn.Principal{Subject: "serviceaccount:ci", Scopes: []string{"acme/app:write"}}, authz.WriteSelf, host, false},
		{"anonymous writes self", authn.Principal{Scopes: []string{"acme/app:write"}}, authz.WriteSelf, host, false},
		{"write self on repository", human("acme/app:write"), authz.WriteSelf, private, false},
		{"no scopes administers host", alice(), authz.HostAdmin, host, false},
		{"admin scope reads", alice("acme/app:admin"), authz.Read, private, true},
		{"admin scope writes", alice("acme/app:admin"), authz.Write, private, true},
		{"admin scope administers", alice("acme/app:admin"), authz.Admin, private, true},
		{"admin scope administers public", alice("acme/app:admin"), authz.Admin, public, true},
		{"write scope administers", alice("acme/app:write"), authz.Admin, private, false},
		{"anonymous administers public", anonymous, authz.Admin, public, false},
		{"wildcard admin administers", alice("acme/*:admin"), authz.Admin, private, true},
		{"wildcard admin on organization", alice("acme/*:admin"), authz.Admin, org, true},
		{"repository admin on organization", alice("acme/app:admin"), authz.Admin, org, false},
		{"wildcard write on organization", alice("acme/*:write"), authz.Admin, org, false},
		{"empty repository scope on organization", alice("acme/:admin"), authz.Admin, org, false},
		{"other organization's admin", alice("other/*:admin"), authz.Admin, org, false},
		{"admin reads organization", alice("acme/*:admin"), authz.Read, org, false},
		{"admin writes organization", alice("acme/*:admin"), authz.Write, org, false},
		{"admin on invalid organization", alice("acme/*:admin"), authz.Admin, authz.Resource{Org: "-acme"}, false},
		{"admin on invalid repository", alice("acme/*:admin"), authz.Admin, authz.Resource{Org: "acme", Repo: "a.git"}, false},
		{"admin on host", alice("acme/*:admin"), authz.Admin, host, false},
		{"host admin", alice("host:admin"), authz.HostAdmin, host, true},
		{"host admin among scopes", alice("acme/app:read", "host:admin"), authz.HostAdmin, host, true},
		{"anonymous host admin", authn.Principal{Scopes: []string{"host:admin"}}, authz.HostAdmin, host, false},
		{"repository admin on host", alice("acme/*:admin"), authz.HostAdmin, host, false},
		{"host admin on organization", alice("host:admin"), authz.HostAdmin, org, false},
		{"host admin on repository", alice("host:admin"), authz.HostAdmin, private, false},
		{"host admin reads", alice("host:admin"), authz.Read, private, false},
		{"host admin writes", alice("host:admin"), authz.Write, private, false},
		{"host admin administers", alice("host:admin"), authz.Admin, private, false},
		{"host admin on host, read", alice("host:admin"), authz.Read, host, false},
		{"empty repository", alice("acme/*:write"), authz.Read, authz.Resource{Org: "acme"}, false},
		{"empty repository, public", anonymous, authz.Read, authz.Resource{Org: "acme", Public: true}, false},
		{"invalid repository", alice("acme/*:write"), authz.Read, authz.Resource{Org: "acme", Repo: "a.git"}, false},
		{"empty organization", alice("/*:write"), authz.Read, authz.Resource{Repo: "app"}, false},
	} {
		ok, err := builtin.New().Check(t.Context(), tc.p, tc.act, tc.res)
		if ok != tc.want || err != nil {
			t.Errorf("%s: got %v, %v, want %v", tc.name, ok, err, tc.want)
		}
	}
}

func TestCheckScope(t *testing.T) {
	for s, ok := range map[string]bool{
		"acme/app:read":  true,
		"acme/app:write": true,
		"acme/*:write":   true,
		"acme/app:admin": true,
		"acme/*:admin":   true,
		"host:admin":     true,
		"host:write":     false,
		"host:admin:x":   false,
		"acme/app:owner": false,
		"acme/app":       false,
		"acme:read":      false,
		"*/app:read":     false,
		"Acme/app:read":  false,
		"acme/a:b:read":  false,
		"acme/../x:read": false,
		"":               false,
	} {
		if err := builtin.CheckScope(s); (err == nil) != ok {
			t.Errorf("CheckScope(%q) = %v, want ok %v", s, err, ok)
		}
	}
}
