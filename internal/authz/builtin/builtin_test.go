package builtin_test

import (
	"regexp"
	"strings"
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
	ci := func(scopes ...string) authn.Principal {
		return authn.Principal{Subject: "serviceaccount:ci", Scopes: scopes}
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
		{"unknown action", alice("acme/app:admin", "host:admin"), authz.ManageSSHKeys + 1, private, false},
		{"unknown action on host", alice("acme/app:admin", "host:admin"), authz.ManageSSHKeys + 1, host, false},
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
		{"check scope writes self", human("acme/*:check"), authz.WriteSelf, host, false},
		{"no scopes manages SSH keys", human(), authz.ManageSSHKeys, host, true},
		{"read scope manages SSH keys", human("acme/app:read"), authz.ManageSSHKeys, host, true},
		{"write scope manages SSH keys", human("acme/app:write"), authz.ManageSSHKeys, host, true},
		{"anonymous manages SSH keys", anonymous, authz.ManageSSHKeys, host, false},
		{"service admin manages SSH keys", ci("host:admin", "acme/*:admin"), authz.ManageSSHKeys, host, false},
		{"unknown subject manages SSH keys", alice("host:admin"), authz.ManageSSHKeys, host, false},
		{"subject without issuer manages SSH keys", authn.Principal{Subject: "oidc:alice"}, authz.ManageSSHKeys, host, false},
		{"SSH keys on organization", human("acme/*:admin"), authz.ManageSSHKeys, org, false},
		{"SSH keys on repository", human("acme/app:admin"), authz.ManageSSHKeys, private, false},
		{"SSH keys on public host", human(), authz.ManageSSHKeys, authz.Resource{Public: true}, false},
		{"status on exact repository", ci("acme/app:status"), authz.ReportStatus, private, true},
		{"status beside check", ci("acme/*:check", "acme/app:status"), authz.ReportStatus, public, true},
		{"status wildcard", ci("acme/*:status"), authz.ReportStatus, private, false},
		{"status on other repository", ci("acme/web:status"), authz.ReportStatus, private, false},
		{"status in other organization", ci("other/app:status"), authz.ReportStatus, private, false},
		{"status on organization", ci("acme/app:status"), authz.ReportStatus, org, false},
		{"status on host", ci("acme/app:status"), authz.ReportStatus, host, false},
		{"other scopes report status", ci("acme/app:check", "acme/*:check", "acme/app:read", "acme/app:write", "acme/app:admin", "host:admin"), authz.ReportStatus, public, false},
		{"anonymous reports status", anonymous, authz.ReportStatus, public, false},
		{"human reports status", human("acme/app:status"), authz.ReportStatus, private, false},
		{"invalid service account reports status", authn.Principal{Subject: "serviceaccount:CI", Scopes: []string{"acme/app:status"}}, authz.ReportStatus, private, false},
		{"status grants check", ci("acme/app:status"), authz.Check, private, false},
		{"status grants read", ci("acme/app:status"), authz.Read, private, false},
		{"status grants write", ci("acme/app:status"), authz.Write, private, false},
		{"status grants admin", ci("acme/app:status"), authz.Admin, private, false},
		{"status grants host admin", ci("acme/app:status"), authz.HostAdmin, host, false},
		{"status grants write self", human("acme/app:status"), authz.WriteSelf, host, false},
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
		ok, err := builtin.New().Check(t.Context(), tc.p, "", tc.act, tc.res)
		if ok != tc.want || err != nil {
			t.Errorf("%s: got %v, %v, want %v", tc.name, ok, err, tc.want)
		}
	}
}

// The account and resource IDs neither grant nor refuse anything.
func TestCheckIgnoresIDs(t *testing.T) {
	human := authn.Principal{Subject: authn.HumanSubject("https://idp.example.com", "alice"), Scopes: []string{"acme/app:write", "host:admin"}}
	for name, tc := range map[string]struct {
		p    authn.Principal
		act  authz.Action
		res  authz.Resource
		want bool
	}{
		"scope grants":           {human, authz.Write, authz.Resource{Org: "acme", Repo: "app"}, true},
		"scope doesn't grant":    {human, authz.Write, authz.Resource{Org: "acme", Repo: "web"}, false},
		"host":                   {human, authz.HostAdmin, authz.Resource{}, true},
		"anonymous reads public": {authn.Principal{}, authz.Read, authz.Resource{Org: "acme", Repo: "app", Public: true}, true},
		"anonymous writes":       {authn.Principal{}, authz.Write, authz.Resource{Org: "acme", Repo: "app"}, false},
	} {
		for _, id := range []string{"", "01JF000000000000000000000A", "not an ID"} {
			tc.res.OrgID, tc.res.RepoID = id, id
			if ok, err := builtin.New().Check(t.Context(), tc.p, id, tc.act, tc.res); ok != tc.want || err != nil {
				t.Errorf("%s with ID %q: got %v, %v, want %v", name, id, ok, err, tc.want)
			}
		}
	}
}

// Only the check scope of a service account grants Check, and it grants nothing
// else.
func TestCheckReport(t *testing.T) {
	const ci = "serviceaccount:ci"
	alice := authn.HumanSubject("https://idp.example.com", "alice")
	private := authz.Resource{Org: "acme", Repo: "app"}
	public := authz.Resource{Org: "acme", Repo: "app", Public: true}
	for _, tc := range []struct {
		name    string
		subject string
		scopes  []string
		res     authz.Resource
		want    bool
	}{
		{"check scope", ci, []string{"acme/app:check"}, private, true},
		{"check scope on public", ci, []string{"acme/app:check"}, public, true},
		{"wildcard", ci, []string{"acme/*:check"}, private, true},
		{"beside read", ci, []string{"acme/app:read", "acme/app:check"}, private, true},
		{"no scopes", ci, nil, private, false},
		{"no scopes on public", ci, nil, public, false},
		{"every other scope", ci, []string{"acme/app:read", "acme/app:write", "acme/app:admin", "acme/*:admin", "host:admin"}, private, false},
		{"every other scope on public", ci, []string{"acme/app:read", "acme/app:write", "acme/app:admin", "acme/*:admin", "host:admin"}, public, false},
		{"other repository", ci, []string{"acme/web:check"}, private, false},
		{"other organization", ci, []string{"other/*:check"}, private, false},
		{"organization wildcard", ci, []string{"*/*:check"}, private, false},
		{"extra colon", ci, []string{"acme/app:check:x"}, private, false},
		{"uppercase action", ci, []string{"acme/app:CHECK"}, private, false},
		{"on organization", ci, []string{"acme/*:check"}, authz.Resource{Org: "acme"}, false},
		{"on host", ci, []string{"acme/*:check"}, authz.Resource{}, false},
		{"human", alice, []string{"acme/app:check", "acme/*:admin", "host:admin"}, private, false},
		{"human from before issuer keys", "oidc:alice", []string{"acme/app:check"}, private, false},
		{"anonymous", "", []string{"acme/app:check"}, public, false},
		{"forge", "forge:web", []string{"acme/app:check"}, private, false},
		{"no prefix", "ci", []string{"acme/app:check"}, private, false},
		{"no name", "serviceaccount:", []string{"acme/app:check"}, private, false},
		{"bad name", "serviceaccount:CI", []string{"acme/app:check"}, private, false},
		{"prefix in capitals", "ServiceAccount:ci", []string{"acme/app:check"}, private, false},
	} {
		p := authn.Principal{Subject: tc.subject, Scopes: tc.scopes}
		if ok, err := builtin.New().Check(t.Context(), p, "", authz.Check, tc.res); ok != tc.want || err != nil {
			t.Errorf("%s: got %v, %v, want %v", tc.name, ok, err, tc.want)
		}
	}

	for _, subject := range []string{ci, alice} {
		p := authn.Principal{Subject: subject, Scopes: []string{"acme/app:check", "acme/*:check"}}
		for name, tc := range map[string]struct {
			act authz.Action
			res authz.Resource
		}{
			"Read":                  {authz.Read, private},
			"Write":                 {authz.Write, private},
			"Write on public":       {authz.Write, public},
			"Admin":                 {authz.Admin, private},
			"Admin on organization": {authz.Admin, authz.Resource{Org: "acme"}},
			"HostAdmin":             {authz.HostAdmin, authz.Resource{}},
			"WriteSelf":             {authz.WriteSelf, authz.Resource{}},
		} {
			if ok, err := builtin.New().Check(t.Context(), p, "", tc.act, tc.res); ok || err != nil {
				t.Errorf("%s with only check, %s: got %v, %v, want a denial", subject, name, ok, err)
			}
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
		"acme/app:check": true,
		"acme/*:check":   true,
		"acme/ci:status": true,
		"acme/*:status":  false,
		"host:admin":     true,
		"host:check":     false,
		"*/*:check":      false,
		"acme/app:Check": false,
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

func TestCheckGroupScope(t *testing.T) {
	for s, ok := range map[string]bool{
		"acme/app:read":  true,
		"acme/*:write":   true,
		"acme/*:admin":   true,
		"host:admin":     true,
		"acme/app:check": false,
		"acme/*:check":   false,
		"acme/ci:status": false,
		"acme/app:owner": false,
		"acme:admin":     false,
		"":               false,
	} {
		if err := builtin.CheckGroupScope(s); (err == nil) != ok {
			t.Errorf("CheckGroupScope(%q) = %v, want ok %v", s, err, ok)
		}
	}
}

// scopeSyntax is the syntax in Spec 9, section 8.2, before the
// exceptions for host:admin, api, .git and wildcard status scopes.
var scopeSyntax = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,37}[a-z0-9])?/(\*|[a-z0-9][a-z0-9._-]{0,99}):(read|write|admin|check|status)$`)

// FuzzCheckScope checks that CheckScope accepts exactly the syntax of the spec,
// that groups cannot grant reporting scopes, and that each such scope
// lets only a service account report and only through the matching action.
func FuzzCheckScope(f *testing.F) {
	for _, s := range []string{
		"acme/app:read", "acme/*:write", "acme/app:admin", "acme/app:check", "acme/*:check", "host:admin",
		"", "host:check", "*/*:check", "api/app:check", "acme/app.git:check", "acme/app:check:x", "acme/app:CHECK",
		"acme/app:status", "acme/*:status", "acme/app:status:x", "acme/app.git:status",
		"acme/app/x:check", "acme:check", "acme/:check", "acme/app:check\n", "acme/app",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		valid := s == "host:admin" ||
			scopeSyntax.MatchString(s) && !strings.HasPrefix(s, "api/") && !strings.Contains(s, ".git:") && !strings.HasSuffix(s, "/*:status")
		check := strings.HasSuffix(s, ":check")
		status := strings.HasSuffix(s, ":status")
		if err := builtin.CheckScope(s); (err == nil) != valid {
			t.Fatalf("CheckScope(%q) = %v, want ok %v", s, err, valid)
		}
		if err := builtin.CheckGroupScope(s); (err == nil) != (valid && !check && !status) {
			t.Fatalf("CheckGroupScope(%q) = %v, want ok %v", s, err, valid && !check && !status)
		}

		target, _, _ := strings.Cut(s, ":")
		org, repo, _ := strings.Cut(target, "/")
		if repo == "*" {
			repo = "app"
		}
		res := authz.Resource{Org: org, Repo: repo}
		for subject, service := range map[string]bool{
			"serviceaccount:ci": true,
			authn.HumanSubject("https://idp.example.com", "alice"): false,
		} {
			p := authn.Principal{Subject: subject, Scopes: []string{s}}
			for act, matches := range map[authz.Action]bool{authz.Check: check, authz.ReportStatus: status} {
				want := service && valid && matches
				if ok, err := builtin.New().Check(t.Context(), p, "", act, res); ok != want || err != nil {
					t.Fatalf("%s with %q action %d: got %v, %v, want %v", subject, s, act, ok, err, want)
				}
			}
		}
	})
}
