package main

import (
	"encoding/json/v2"
	"errors"
	"flag"
	"io"
	"maps"
	"net"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/forge/profiles"
	"github.com/KimNorgaard/margit/internal/serverconfig"
)

// settingsFile returns the -config flag for a new file with settings.
func settingsFile(t *testing.T, settings map[string]any) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"version": 1, "server": "margit-forge", "settings": settings})
	if err != nil {
		t.Fatal(err)
	}
	return "-config=" + writeFile(t, string(b))
}

func TestSettingsSchema(t *testing.T) {
	fs := flag.NewFlagSet("", flag.ContinueOnError)
	addServeFlags(fs)
	got := map[string]serverconfig.Kind{}
	fs.VisitAll(func(f *flag.Flag) {
		kind := serverconfig.String
		if g, ok := f.Value.(flag.Getter); ok {
			switch v := g.Get().(type) {
			case bool:
				kind = serverconfig.Bool
			case int:
				kind = serverconfig.Int
			case string:
			default:
				t.Errorf("-%s has the unexpected type %T", f.Name, v)
			}
		}
		if f.Name == "projected-repository" {
			kind = serverconfig.Strings
		}
		got[f.Name] = kind
	})
	if !maps.Equal(got, settingsSchema) {
		t.Errorf("the flags are %v, the schema is %v", got, settingsSchema)
	}
}

// Each setting changes its own field and no other, and a flag on the command line
// replaces the value from the file.
func TestSettings(t *testing.T) {
	type values struct {
		file         any
		args         []string
		inFile, flag func(*serveConfig)
	}
	tests := map[string]values{
		"trace-percent": {
			50,
			[]string{"0"},
			func(c *serveConfig) { c.tracing.Percent = 50 },
			func(c *serveConfig) { c.tracing.Percent = 0 },
		},
		"profile-handle-format": {
			"full",
			[]string{"local-part"},
			func(c *serveConfig) { c.profiles.format = profiles.Full },
			func(c *serveConfig) { c.profiles.format = profiles.LocalPart },
		},
		"profile-reserved-handles": {
			"ops,root",
			[]string{"web"},
			func(c *serveConfig) { c.profiles.reserved = []string{"ops", "root"} },
			func(c *serveConfig) { c.profiles.reserved = []string{"web"} },
		},
		"projected-repository": {
			[]string{testAccount, otherAccount},
			[]string{"01JF0000000000000000000002", "01JF0000000000000000000003"},
			func(c *serveConfig) { c.projected = []string{testAccount, otherAccount} },
			func(c *serveConfig) {
				c.projected = []string{"01JF0000000000000000000002", "01JF0000000000000000000003"}
			},
		},
	}
	for name, field := range map[string]func(*serveConfig) *string{
		"listen":                  func(c *serveConfig) *string { return &c.listen },
		"admin-listen":            func(c *serveConfig) *string { return &c.adminListen },
		"storage-url":             func(c *serveConfig) *string { return &c.urls.storage },
		"clone-url":               func(c *serveConfig) *string { return &c.urls.clone },
		"ssh-login-storage-url":   func(c *serveConfig) *string { return &c.urls.sshLogin },
		"public-url":              func(c *serveConfig) *string { return &c.auth.publicURL },
		"oidc-scopes":             func(c *serveConfig) *string { return &c.auth.scopes },
		"oidc-algorithms":         func(c *serveConfig) *string { return &c.auth.algorithms },
		"oidc-issuer":             func(c *serveConfig) *string { return &c.auth.issuer },
		"oidc-client-id":          func(c *serveConfig) *string { return &c.auth.clientID },
		"oidc-client-secret-file": func(c *serveConfig) *string { return &c.auth.clientSecretFile },
		"session-secret-file":     func(c *serveConfig) *string { return &c.auth.sessionSecretFile },
		"login-key-file":          func(c *serveConfig) *string { return &c.auth.loginKeyFile },
		"csrf-key-file":           func(c *serveConfig) *string { return &c.auth.csrfKeyFile },
		"database-dsn-file":       func(c *serveConfig) *string { return &c.profiles.dsnFile },
		"profile-handle-claim":    func(c *serveConfig) *string { return &c.profiles.claim },
		"reviewer-secret-file":    func(c *serveConfig) *string { return &c.pulls.reviewerSecretFile },
		"forge-credential-file":   func(c *serveConfig) *string { return &c.pulls.forgeCredentialFile },
		"storage-public-url":      func(c *serveConfig) *string { return &c.pulls.storagePublicURL },
		"trace-collector":         func(c *serveConfig) *string { return &c.tracing.Collector },
		"trace-ca-file":           func(c *serveConfig) *string { return &c.tracing.CAFile },
		"trace-cert-file":         func(c *serveConfig) *string { return &c.tracing.CertFile },
		"trace-key-file":          func(c *serveConfig) *string { return &c.tracing.KeyFile },
	} {
		tests[name] = values{
			"file",
			[]string{"flag"},
			func(c *serveConfig) { *field(c) = "file" },
			func(c *serveConfig) { *field(c) = "flag" },
		}
	}
	for name, field := range map[string]func(*serveConfig) *bool{
		"profile-assign-handles": func(c *serveConfig) *bool { return &c.profiles.assign },
		"browser-pull-requests":  func(c *serveConfig) *bool { return &c.pulls.forms },
		"recover-merges":         func(c *serveConfig) *bool { return &c.pulls.recoverMerges },
		"api-merges":             func(c *serveConfig) *bool { return &c.pulls.apiMerges },
		"browser-merge":          func(c *serveConfig) *bool { return &c.pulls.browserMerge },
		"automatic-versions":     func(c *serveConfig) *bool { return &c.pulls.automaticVersions },
	} {
		tests[name] = values{
			true,
			[]string{"false"},
			func(c *serveConfig) { *field(c) = true },
			func(c *serveConfig) { *field(c) = false },
		}
	}

	check := func(t *testing.T, args []string, want func(*serveConfig)) {
		t.Helper()
		fs := flag.NewFlagSet("", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		got := addServeFlags(fs)
		if _, _, err := parseServe(t.Context(), fs, args, got); err != nil {
			t.Fatal(err)
		}
		expected := addServeFlags(flag.NewFlagSet("", flag.ContinueOnError))
		want(expected)
		if !reflect.DeepEqual(got, expected) {
			t.Errorf("%v: got %+v, want %+v", args, got, expected)
		}
	}
	for name := range settingsSchema {
		t.Run(name, func(t *testing.T) {
			tt, ok := tests[name]
			if !ok {
				t.Fatal("the setting has no test")
			}
			file := settingsFile(t, map[string]any{name: tt.file})
			check(t, []string{file}, tt.inFile)
			args := []string{file}
			for _, v := range tt.args {
				args = append(args, "-"+name+"="+v)
			}
			check(t, args, tt.flag)
		})
	}

	check(t, []string{settingsFile(t, map[string]any{"projected-repository": []string{}})}, func(*serveConfig) {})
	check(t, []string{settingsFile(t, map[string]any{"listen": "file"}), "-listen=a", "-listen=b"}, func(c *serveConfig) { c.listen = "b" })
}

// The checks of serve see the settings from both sources, and those set to an empty
// value or to their default.
func TestConfigFileChecks(t *testing.T) {
	const url = "https://git.example.com"
	for name, tt := range map[string]struct {
		settings map[string]any
		args     []string
		usage    bool
		want     string
	}{
		"explicit default":       {map[string]any{"trace-percent": 1}, nil, false, "tracing requires -trace-collector"},
		"empty credential":       {map[string]any{"forge-credential-file": ""}, nil, true, "-forge-credential-file must not be empty"},
		"empty link":             {map[string]any{"storage-public-url": ""}, nil, true, "-storage-public-url needs -reviewer-secret-file"},
		"flag replaces true":     {map[string]any{"api-merges": true, "recover-merges": true, "forge-credential-file": "x", "reviewer-secret-file": "x"}, []string{"-recover-merges=false"}, true, "-api-merges needs -recover-merges"},
		"flag replaces with ''":  {nil, []string{"-storage-url="}, true, "-storage-url is required"},
		"invalid value":          {map[string]any{"profile-handle-format": "sentinel"}, nil, true, "profile-handle-format has an invalid value"},
		"repeated repository":    {map[string]any{"projected-repository": []string{testAccount, testAccount}}, nil, true, "distinct canonical ULIDs"},
		"wrong type, overridden": {map[string]any{"trace-percent": "sentinel"}, []string{"-trace-percent=5"}, true, "trace-percent must be a 64-bit integer"},
		"unknown setting":        {map[string]any{"sentinel": "sentinel"}, nil, true, "unknown setting"},
		"config in the file":     {map[string]any{"config": "sentinel"}, nil, true, "unknown setting"},
		"two files":              {nil, []string{"-config=sentinel"}, true, "value for -config\n"},
	} {
		t.Run(name, func(t *testing.T) {
			settings := map[string]any{"storage-url": url}
			maps.Copy(settings, tt.settings)
			wantRefused(t, append([]string{settingsFile(t, settings)}, tt.args...), tt.usage, tt.want)
		})
	}
	wantRefused(t, []string{"-config=" + filepath.Join(t.TempDir(), "sentinel")}, false, "cannot read the configuration file")
	wantRefused(t, []string{"-config=" + writeFile(t, "sentinel")}, true, "must be one valid JSON object")
}

// wantRefused checks that serve fails with want and never shows the word sentinel.
func wantRefused(t *testing.T, args []string, usage bool, want string) {
	t.Helper()
	var out strings.Builder
	err := run(t.Context(), append([]string{"serve"}, args...), io.Discard, &out)
	if err == nil {
		t.Fatal("no error")
	}
	if text := out.String() + err.Error(); errors.Is(err, errUsage) != usage || !strings.Contains(text, want) || strings.Contains(text, "sentinel") {
		t.Errorf("got %q, want usage error %v, %q and no sentinel", text, usage, want)
	}
}

func TestStartupErrorsHideValues(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	p := newIdP(t)
	p.doc = map[string]any{"issuer": "https://sentinel.example.com"}
	missing := filepath.Join(t.TempDir(), "sentinel")
	const malformed = ": the file must hold 32 bytes"
	for _, tt := range []struct {
		name, value string
		usage       bool
		want        string
	}{
		{"oidc-client-secret-file", missing, false, "-oidc-client-secret-file: no such file"},
		{"oidc-client-secret-file", t.TempDir(), false, "-oidc-client-secret-file: can't read the file"},
		{"session-secret-file", missing, false, "-session-secret-file: no such file"},
		{"login-key-file", writeFile(t, "sentinel"), false, "-login-key-file" + malformed},
		{"csrf-key-file", writeFile(t, "sentinel"), false, "-csrf-key-file" + malformed},
		{"database-dsn-file", missing, false, "-database-dsn-file: no such file"},
		{"oidc-algorithms", "sentinel", true, "-oidc-algorithms: a signature algorithm isn't one of"},
		{"oidc-issuer", "http://sentinel.example.com", false, "-oidc-issuer: must be an https URL"},
		{"oidc-issuer", "https://127.0.0.1:1/sentinel", false, "-oidc-issuer: can't reach the identity provider"},
		{"oidc-issuer", p.URL, false, "-oidc-issuer: must be an https URL"},
	} {
		args := authArgs(t, "https://127.0.0.1:1")
		args["storage-url"] = "https://git.example.com"
		args[tt.name] = tt.value
		wantRefused(t, flags(args), tt.usage, tt.want)
	}

	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	for _, name := range []string{"listen", "admin-listen"} {
		wantRefused(t, []string{"-storage-url=https://git.example.com", "-" + name + "=sentinel"}, false, "-"+name+": can't listen on the address")
		wantRefused(t, []string{"-storage-url=https://git.example.com", "-" + name + "=" + ln.Addr().String()}, false, "-"+name+": the address is already in use")
	}
	for _, arg := range []string{"-sentinel", "sentinel", "-trace-percent=sentinel"} {
		wantRefused(t, []string{"-storage-url=https://git.example.com", arg}, true, "invalid command line")
	}
}

// The same settings start the same forge from flags and from a file.
func TestServeConfigFile(t *testing.T) {
	p := newIdP(t)
	storage := profileStorage(t, p, map[string]string{"login-1": testAccount})
	args := authArgs(t, p.URL)
	args["storage-url"] = storage.URL
	args["oidc-scopes"] = "openid,email"
	settings := map[string]any{"listen": "sentinel"} // startForge passes -listen, which replaces it.
	for name, v := range args {
		settings[name] = v
	}
	for name, list := range map[string][]string{"flags": flags(args), "file": {settingsFile(t, settings)}} {
		t.Run(name, func(t *testing.T) {
			base, stop := startForge(t, list)
			wantSignIn(t, p, base, "login-1", "alice@example.com")
			stop()
		})
	}
}
