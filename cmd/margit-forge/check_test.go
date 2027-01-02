package main

import (
	"errors"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// collaborationArgs returns the flags of a forge with every optional feature
// except tracing. All its services are at addr.
func collaborationArgs(t *testing.T, addr string) map[string]string {
	t.Helper()
	args := authArgs(t, "https://"+addr)
	maps.Copy(args, map[string]string{
		"storage-url":            "https://" + addr,
		"storage-public-url":     "https://git.example.com",
		"ssh-login-storage-url":  "https://git.example.com",
		"database-dsn-file":      writeFile(t, "postgres://sentinel:sentinel@"+addr+"/sentinel?sslmode=disable"),
		"profile-assign-handles": "true",
		"profile-handle-claim":   "email",
		"profile-handle-format":  "local-part",
		"reviewer-secret-file":   writeFile(t, keyText(4)),
		"forge-credential-file":  writeFile(t, "forge:"+keyText(5)),
		"browser-pull-requests":  "true",
		"recover-merges":         "true",
		"api-merges":             "true",
		"browser-merge":          "true",
		"automatic-versions":     "true",
		"projected-repository":   testAccount,
	})
	return args
}

func TestConfigCheck(t *testing.T) {
	const storage = "-storage-url=https://git.example.com"
	signIn := append(flags(authArgs(t, "https://127.0.0.1:1")), storage)
	profiles := slices.Concat(signIn, []string{"-database-dsn-file=" + writeFile(t, "postgres://sentinel:sentinel@127.0.0.1:1/sentinel?sslmode=disable")})
	pulls := slices.Concat(profiles, []string{"-reviewer-secret-file=" + writeFile(t, keyText(4))})
	full := flags(collaborationArgs(t, "127.0.0.1:1"))
	recovery := slices.Concat(full, []string{"-api-merges=false", "-browser-merge=false"})
	for name, tt := range map[string]struct {
		args    []string
		skipped []string // the labels after listeners and storage
	}{
		"anonymous":                   {[]string{storage}, nil},
		"empty optional values":       {[]string{storage, "-clone-url=", "-admin-listen=", "-listen=", "-database-dsn-file="}, nil},
		"clone URL":                   {[]string{storage, "-clone-url=https://git.example.com"}, []string{"links"}},
		"service and host names":      {[]string{storage, "-listen=host.invalid:http"}, nil},
		"projection without database": {[]string{storage, "-projected-repository=" + testAccount}, []string{"projection"}},
		"file":                        {[]string{settingsFile(t, map[string]any{"storage-url": "https://git.example.com"})}, nil},
		"flag replaces invalid value": {[]string{settingsFile(t, map[string]any{"storage-url": "sentinel"}), storage}, nil},
		"sign-in":                     {signIn, []string{"sign-in", "sign-in keys"}},
		"profiles":                    {profiles, []string{"sign-in", "sign-in keys", "PostgreSQL", "PostgreSQL grants"}},
		"no enrolled repositories":    {pulls, []string{"sign-in", "sign-in keys", "PostgreSQL", "PostgreSQL grants", "pull requests", "projection"}},
		"merge recovery":              {recovery, []string{"links", "sign-in", "sign-in keys", "PostgreSQL", "PostgreSQL grants", "pull requests", "registration", "review", "automatic versions", "merge recovery", "projection"}},
		"collaboration":               {full, []string{"links", "sign-in", "sign-in keys", "PostgreSQL", "PostgreSQL grants", "pull requests", "registration", "review", "automatic versions", "merge recovery", "merges", "browser merges", "projection"}},
	} {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr strings.Builder
			if err := run(t.Context(), append([]string{"config", "check"}, tt.args...), &stdout, &stderr); err != nil || stderr.Len() > 0 {
				t.Fatalf("err %v, stderr %q", err, stderr.String())
			}
			out := stdout.String()
			if !strings.HasPrefix(out, "static checks passed\n") {
				t.Errorf("unexpected output %q", out)
			}
			var got []string
			for line := range strings.Lines(out) {
				if item, ok := strings.CutPrefix(line, "- "); ok {
					label, _, _ := strings.Cut(item, ":")
					got = append(got, label)
				}
			}
			if want := append([]string{"listeners", "storage"}, tt.skipped...); !slices.Equal(got, want) {
				t.Errorf("skipped %q, want %q", got, want)
			}
			for _, value := range []string{"sentinel", "example.com", "127.0.0.1", testAccount, os.TempDir()} {
				if strings.Contains(out, value) {
					t.Errorf("the output shows %q", value)
				}
			}
		})
	}
}

// Pods that disagree start without an error, so the output names what has to match.
func TestConfigCheckNamesAgreement(t *testing.T) {
	args := collaborationArgs(t, "127.0.0.1:1")
	delete(args, "projected-repository")
	var stdout, stderr strings.Builder
	if err := run(t.Context(), append([]string{"config", "check"}, flags(args)...), &stdout, &stderr); err != nil {
		t.Fatalf("err %v, stderr %q", err, stderr.String())
	}
	for _, want := range []string{
		"every forge pod has the same login key and the same CSRF key",
		"enabled in each repository that registers pull requests",
		"every storage pod has the marker it was enabled with",
		"match the enrolled repositories, even if there are none",
		"every forge pod enrolls the same ones",
	} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("no %q in %q", want, stdout.String())
		}
	}
}

// Every address is that of one listener, which is in use and must get no connection.
func TestConfigCheckIsOffline(t *testing.T) {
	trace, _ := traceCollector(t, false)
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	accepted := make(chan bool, 1)
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			_ = conn.Close()
		}
		accepted <- err == nil
	}()
	addr := ln.Addr().String()
	args := slices.Concat([]string{"-listen=" + addr, "-admin-listen=" + addr},
		flags(collaborationArgs(t, addr)), trace, []string{"-trace-collector=https://" + addr})

	dir := t.TempDir()
	t.Chdir(dir)
	for _, name := range []string{"HOME", "TMPDIR", "XDG_CACHE_HOME", "XDG_CONFIG_HOME"} {
		t.Setenv(name, dir)
	}
	for _, command := range []string{"check", "show"} {
		var stdout, stderr strings.Builder
		if err := run(t.Context(), append([]string{"config", command}, args...), &stdout, &stderr); err != nil {
			t.Errorf("%s: err %v, stderr %q", command, err, stderr.String())
		}
		if !strings.Contains(stdout.String(), "tracing: that the collector") {
			t.Errorf("%s: tracing isn't in %q", command, stdout.String())
		}
	}

	_ = ln.Close()
	if <-accepted {
		t.Error("a check opened a connection")
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) > 0 {
		t.Errorf("the check left %v, err %v", files, err)
	}
}

// The offline commands and serve refuse the same static errors. Only serve doesn't tell
// invalid settings from files that can't be read.
func TestConfigCheckRefusals(t *testing.T) {
	trace, _ := traceCollector(t, false)
	missing := filepath.Join(t.TempDir(), "sentinel")
	malformed := writeFile(t, "sentinel")
	tlsDSN := "postgres://sentinel:sentinel@db.example.com/sentinel?sslmode=verify-full&sslrootcert="
	const invalid, unreadable = true, false
	for name, tt := range map[string]struct {
		args  []string
		usage bool
		want  string
		serve string // what serve says, if that isn't want
	}{
		"missing storage":         {[]string{"-storage-url="}, invalid, "-storage-url is required", ""},
		"unknown flag":            {[]string{"-sentinel"}, invalid, "invalid command line", ""},
		"missing configuration":   {[]string{"-config=" + missing}, unreadable, "cannot read the configuration file", ""},
		"malformed configuration": {[]string{"-config=" + malformed}, invalid, "must be one valid JSON object", ""},
		"incomplete sign-in":      {[]string{"-csrf-key-file="}, invalid, "sign-in needs -csrf-key-file", ""},
		"incomplete merges":       {[]string{"-recover-merges=false"}, invalid, "needs -recover-merges", ""},
		"repeated repository":     {[]string{"-projected-repository=" + testAccount}, invalid, "distinct canonical ULIDs", ""},
		"missing database":        {[]string{"-database-dsn-file="}, invalid, "-reviewer-secret-file needs -database-dsn-file", ""},
		"reserved handle":         {[]string{"-profile-reserved-handles=,"}, invalid, "-profile-reserved-handles: a name in it can't be a handle", ""},

		"missing client secret":   {[]string{"-oidc-client-secret-file=" + missing}, unreadable, "-oidc-client-secret-file: no such file", ""},
		"directory as key":        {[]string{"-login-key-file=" + t.TempDir()}, unreadable, "-login-key-file: can't read the file", ""},
		"empty client secret":     {[]string{"-oidc-client-secret-file=" + writeFile(t, "\n")}, invalid, "-oidc-client-secret-file: the file is empty", ""},
		"malformed key":           {[]string{"-session-secret-file=" + malformed}, invalid, "-session-secret-file: the file must hold 32 bytes", ""},
		"repeated key":            {[]string{"-csrf-key-file=" + writeFile(t, keyText(1))}, invalid, "the csrf key must differ", ""},
		"repeated reviewer key":   {[]string{"-reviewer-secret-file=" + writeFile(t, keyText(1))}, invalid, "the reviewer secret must differ", ""},
		"missing reviewer key":    {[]string{"-reviewer-secret-file=" + missing}, unreadable, "-reviewer-secret-file: no such file", ""},
		"malformed credential":    {[]string{"-forge-credential-file=" + malformed}, invalid, "-forge-credential-file: the file must hold", ""},
		"missing credential":      {[]string{"-forge-credential-file=" + missing}, unreadable, "-forge-credential-file: no such file", ""},
		"missing DSN":             {[]string{"-database-dsn-file=" + missing}, unreadable, "-database-dsn-file: no such file", ""},
		"malformed DSN":           {[]string{"-database-dsn-file=" + malformed}, invalid, "-database-dsn-file: not a valid postgres:// URL", ""},
		"DSN with missing CA":     {[]string{"-database-dsn-file=" + writeFile(t, tlsDSN+missing)}, unreadable, "names a TLS file that can't be used", ""},
		"DSN with malformed CA":   {[]string{"-database-dsn-file=" + writeFile(t, tlsDSN+malformed)}, invalid, "names a TLS file that can't be used", ""},
		"DSN with invalid port":   {[]string{"-database-dsn-file=" + writeFile(t, "postgres://sentinel:sentinel@127.0.0.1:0/sentinel?sslmode=disable")}, invalid, "invalid port", ""},
		"secret in DSN password":  {[]string{"-database-dsn-file=" + writeFile(t, "postgres://sentinel:"+keyText(5)+"@127.0.0.1:1/sentinel?sslmode=disable")}, invalid, "nor the database password may contain it", ""},
		"default percentage":      {[]string{"-trace-percent=1"}, invalid, "tracing requires -trace-collector", ""},
		"incomplete tracing":      {[]string{"-trace-collector=https://sentinel", "-trace-ca-file=" + missing}, invalid, "requires CA, client certificate and key files", ""},
		"invalid percentage":      {append(slices.Clone(trace), "-trace-percent=101"), invalid, "between 1 and 100", ""},
		"malformed trace key":     {append(slices.Clone(trace), "-trace-key-file="+malformed), invalid, "invalid collector client key file", ""},
		"percentage before files": {append(slices.Clone(trace), "-trace-percent=101", "-trace-ca-file="+missing), invalid, "between 1 and 100", ""},
		"missing trace CA":        {append(slices.Clone(trace), "-trace-ca-file="+missing), unreadable, "invalid collector CA file", ""},
		"missing trace cert":      {append(slices.Clone(trace), "-trace-cert-file="+missing), unreadable, "invalid collector client certificate file", ""},
		"missing trace key":       {append(slices.Clone(trace), "-trace-key-file="+missing), unreadable, "invalid collector client key file", ""},
		"issuer without TLS":      {[]string{"-oidc-issuer=http://sentinel.example.com"}, invalid, "-oidc-issuer: must be an https URL", ""},
		"malformed address":       {[]string{"-listen=sentinel"}, invalid, "-listen: must be [host]:port", "-oidc-issuer: can't reach"},
		"port out of range":       {[]string{"-listen=127.0.0.1:65536"}, invalid, "-listen: the port must be from 0 to 65535", "-oidc-issuer: can't reach"},
		"huge port":               {[]string{"-admin-listen=:99999999999999999999"}, invalid, "-admin-listen: the port must be from 0 to 65535", "-oidc-issuer: can't reach"},
		"malformed admin address": {[]string{"-admin-listen=sentinel"}, invalid, "-admin-listen: must be [host]:port", "-oidc-issuer: can't reach"},
	} {
		t.Run(name, func(t *testing.T) {
			// The flags in tt.args come last, so they replace these.
			args := append(flags(collaborationArgs(t, "127.0.0.1:1")), tt.args...)
			for _, command := range []string{"check", "show"} {
				var stdout, stderr strings.Builder
				err := run(t.Context(), append([]string{"config", command}, args...), &stdout, &stderr)
				if err == nil {
					t.Fatalf("%s: no error", command)
				}
				if text := stderr.String() + err.Error(); errors.Is(err, errUsage) != tt.usage || !strings.Contains(text, tt.want) || strings.Contains(text, "sentinel") || stdout.Len() > 0 {
					t.Errorf("%s: got %q, stdout %q, want usage error %v, %q and no sentinel", command, text, stdout.String(), tt.usage, tt.want)
				}
			}

			var stderr strings.Builder
			if tt.serve == "" {
				tt.serve = tt.want
			}
			if err := run(t.Context(), append([]string{"serve"}, args...), io.Discard, &stderr); err == nil || !strings.Contains(stderr.String()+err.Error(), tt.serve) {
				t.Errorf("serve: err %v, output %q, want %q", err, stderr.String(), tt.serve)
			}
		})
	}
}

func TestConfigUsage(t *testing.T) {
	for _, tt := range []struct {
		args []string
		want string
	}{
		{nil, "usage: margit-forge config check|show"},
		{[]string{"nope"}, "usage: margit-forge config check|show"},
		{[]string{"check", "-help"}, "  -storage-url URL"},
		{[]string{"show", "-help"}, "Usage of margit-forge config show:"},
		{[]string{"check", "-storage-url=https://git.example.com", "extra"}, "unexpected argument"},
	} {
		var stdout, stderr strings.Builder
		if err := run(t.Context(), append([]string{"config"}, tt.args...), &stdout, &stderr); !errors.Is(err, errUsage) || !strings.Contains(stderr.String(), tt.want) || stdout.Len() > 0 {
			t.Errorf("%v: err %v, stdout %q, no %q in %q", tt.args, err, stdout.String(), tt.want, stderr.String())
		}
	}
}
