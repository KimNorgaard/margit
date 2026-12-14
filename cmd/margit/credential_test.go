package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

// helper runs margit auth git-credential op with input in dir.
func helper(t *testing.T, dir string, vars map[string]string, op, input string) (code int, stdout, stderr string) {
	t.Helper()
	return invoke(t, invocation{dir: dir, stdin: input, vars: vars}, "auth", "git-credential", op)
}

func TestCredentialGet(t *testing.T) {
	dir := t.TempDir()
	tok := testToken(t, "user:alice", time.Now().Add(time.Hour))
	writeHosts(t, dir, map[string]*entry{"https://git.example.com": {Token: tok, RefreshToken: "r"}})
	password := "protocol=https\nhost=git.example.com\nusername=margit\npassword=" + tok + "\n"
	bearer := "capability[]=authtype\nauthtype=Bearer\ncredential=" + tok + "\nephemeral=1\nprotocol=https\nhost=git.example.com\n"
	for in, want := range map[string]string{
		"protocol=https\nhost=git.example.com\n":                                    password,
		"protocol=https\nhost=git.example.com\npath=acme/app.git\nusername=bob\n\n": password,
		"capability[]=state\nprotocol=https\nhost=git.example.com\n":                password,
		// git 2.46 and later send every capability they have.
		"capability[]=authtype\ncapability[]=state\nprotocol=https\nhost=git.example.com\nwwwauth[]=Bearer realm=\"margit\"": bearer,
	} {
		if code, out, errs := helper(t, dir, nil, "get", in); code != 0 || out != want || errs != "" {
			t.Errorf("%q: exit %d, %q, %q", in, code, out, errs)
		}
	}
	// Only the exact host gets an answer.
	for _, in := range []string{
		"protocol=https\nhost=git.example.com:8443\n",
		"protocol=https\nhost=example.com\n",
		"protocol=https\nhost=other.example\n",
		"host=git.example.com\n",
		"protocol=https\n",
		"protocol=http\nhost=git.example.com\n",
		"protocol=ssh\nhost=git.example.com\n",
	} {
		if code, out, _ := helper(t, dir, nil, "get", in); code != 0 || out != "" {
			t.Errorf("%q: exit %d, answered %q", in, code, out)
		}
	}
	// git sends requests without a protocol or a host, which aren't for us.
	for _, in := range []string{"host=git.example.com\n", "protocol=https\n"} {
		if code, out, errs := helper(t, dir, nil, "get", in); code != 0 || out != "" || errs != "" {
			t.Errorf("%q: exit %d, %q, %q", in, code, out, errs)
		}
	}
}

func TestCredentialRefuses(t *testing.T) {
	dir := t.TempDir()
	writeHosts(t, dir, map[string]*entry{"https://git.example.com": {Token: "t"}})
	for name, in := range map[string]string{
		"CR":        "protocol=https\r\nhost=git.example.com\n",
		"NUL":       "protocol=https\nhost=git.example.com\x00evil\n",
		"escape":    "protocol=https\nhost=git.example.com\npath=\x1b[2J\n",
		"long line": "protocol=https\nhost=git.example.com\npath=" + strings.Repeat("a", maxCredentialLine) + "\n",
		"no key":    "protocol=https\nhost=git.example.com\n=x\n",
		"no equals": "protocol=https\nhost=git.example.com\nhello\n",
	} {
		if code, out, _ := helper(t, dir, nil, "get", in); code != 1 || out != "" {
			t.Errorf("%s: exit %d, answered %q", name, code, out)
		}
	}
	long := "protocol=https\nhost=git.example.com\npath=" + strings.Repeat("a", maxCredentialLine-5) + "\n"
	if code, out, _ := helper(t, dir, nil, "get", long); code != 0 || out == "" {
		t.Errorf("a line of %d bytes: exit %d", maxCredentialLine, code)
	}
}

func TestCredentialLongLastLine(t *testing.T) {
	in := "path=" + strings.Repeat("a", maxCredentialLine-4)
	if _, err := parseCredential(iotest.DataErrReader(strings.NewReader(in))); err == nil {
		t.Errorf("a last line of %d bytes with io.EOF was read", len(in))
	}
}

func TestCredentialBadToken(t *testing.T) {
	for name, tok := range map[string]string{
		"newline": "mgt_x\nusername=attacker",
		"CR":      "mgt_x\r",
		"long":    "mgt_" + strings.Repeat("a", maxCredentialLine),
	} {
		vars := map[string]string{"MARGIT_HOST": "git.example.com", "MARGIT_TOKEN": tok}
		code, out, errs := helper(t, t.TempDir(), vars, "get", "protocol=https\nhost=git.example.com\n")
		if code != 0 || out != "" || strings.Contains(errs, tok) {
			t.Errorf("%s: exit %d, answered %q", name, code, out)
		}
	}
}

func TestCredentialIgnores(t *testing.T) {
	dir := t.TempDir()
	tok := testToken(t, "user:alice", time.Now().Add(time.Hour))
	writeHosts(t, dir, map[string]*entry{"https://git.example.com": {Token: tok}})
	in := "protocol=https\nhost=git.example.com\nusername=margit\npassword=" + tok + "\n"
	for _, op := range []string{"store", "approve", "capability"} {
		if code, out, errs := helper(t, dir, nil, op, in); code != 0 || out != "" || errs != "" {
			t.Errorf("%s: exit %d, %q, %q", op, code, out, errs)
		}
	}
	if readHosts(t, dir)["https://git.example.com"].Token != tok {
		t.Error("store changed the store")
	}
}

func TestCredentialNoToken(t *testing.T) {
	dir := t.TempDir()
	writeHosts(t, dir, map[string]*entry{"https://git.example.com": {}})
	code, out, errs := helper(t, dir, nil, "get", "protocol=https\nhost=git.example.com\n")
	if code != 0 || out != "" || !strings.Contains(errs, "run margit auth login") {
		t.Errorf("exit %d, %q, %q", code, out, errs)
	}
}

func TestCredentialEnvToken(t *testing.T) {
	dir := t.TempDir()
	vars := map[string]string{"MARGIT_HOST": "git.example.com", "MARGIT_TOKEN": "mgt_env"}
	if code, out, _ := helper(t, dir, vars, "get", "protocol=https\nhost=git.example.com\n"); code != 0 || !strings.Contains(out, "password=mgt_env\n") {
		t.Errorf("exit %d, %q", code, out)
	}
	if code, out, _ := helper(t, dir, vars, "get", "protocol=https\nhost=other.example\n"); code != 0 || out != "" {
		t.Errorf("other host: exit %d, %q", code, out)
	}
	if code, out, _ := helper(t, dir, map[string]string{"MARGIT_TOKEN": "mgt_env"}, "get", "protocol=https\nhost=git.example.com\n"); code != 2 || out != "" {
		t.Errorf("no MARGIT_HOST: exit %d, %q", code, out)
	}
	// An erase of MARGIT_TOKEN leaves a stored token alone.
	writeHosts(t, dir, map[string]*entry{"https://git.example.com": {Token: "mgt_stored"}})
	if code, _, _ := helper(t, dir, vars, "erase", "protocol=https\nhost=git.example.com\npassword=mgt_env\n"); code != 0 || readHosts(t, dir)["https://git.example.com"].Token != "mgt_stored" {
		t.Errorf("erase of MARGIT_TOKEN: exit %d, %+v", code, readHosts(t, dir))
	}
}

func TestCredentialErase(t *testing.T) {
	for name, credStore := range map[string]string{"file": "", "helper": "test"} {
		t.Run(name, func(t *testing.T) {
			l := expiring(t)
			if credStore != "" {
				useFakeHelper(t)
				l.host.lifetime = time.Minute
				if code, _, errs := l.run("auth", "login", "--credential-store", credStore); code != 0 {
					t.Fatalf("login: %q", errs)
				}
				l.host.lifetime = 8 * time.Hour
			}
			host := strings.TrimPrefix(l.host.srv.URL, "http://")
			req := "protocol=http\nhost=" + host + "\n"
			refreshes := 0
			for form, erase := range map[string]func(tok string) string{
				"password": func(tok string) string { return req + "password=" + tok + "\n" },
				// After a 401, git sends a Bearer token back without a password.
				"credential": func(tok string) string {
					return "capability[]=authtype\nauthtype=Bearer\ncredential=" + tok + "\nephemeral=1\n" + req
				},
			} {
				sec, err := l.entry().secret(t.Context(), l.host.srv.URL)
				if err != nil {
					t.Fatal(err)
				}
				// A token other than the stored one changes nothing.
				if code, _, _ := helper(t, l.dir, nil, "erase", erase("mgt_other")); code != 0 {
					t.Errorf("%s: erase other: exit %d", form, code)
				}
				if got, _ := l.entry().secret(t.Context(), l.host.srv.URL); got != sec {
					t.Errorf("%s: erase of another token changed %+v to %+v", form, sec, got)
				}
				if code, _, _ := helper(t, l.dir, nil, "erase", erase(sec.Token)); code != 0 {
					t.Errorf("%s: erase: exit %d", form, code)
				}
				if got, _ := l.entry().secret(t.Context(), l.host.srv.URL); got.Token != "" || got.RefreshToken != sec.RefreshToken {
					t.Errorf("%s: after erase %+v", form, got)
				}
				// get after an erase refreshes.
				refreshes++
				code, out, errs := invoke(t, invocation{dir: l.dir, idp: l.idp.srv.Client().Transport, stdin: req}, "auth", "git-credential", "get")
				if code != 0 || !strings.Contains(out, "password=mgt_") || l.idp.refreshes != refreshes {
					t.Errorf("%s: get: exit %d, %q, %q, refreshes %d", form, code, out, errs, l.idp.refreshes)
				}
			}
		})
	}
}

func TestSetupGit(t *testing.T) {
	dir := t.TempDir()
	writeHosts(t, dir, map[string]*entry{"https://git.example.com": {Token: "t"}})
	cfg := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(cfg, []byte("[credential \"https://git.example.com\"]\n\thelper = osxkeychain\n\thelper = cache\n[credential \"https://other.example\"]\n\thelper = store\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", cfg)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	if code, _, errs := runIn(t, dir, nil, "auth", "setup-git"); code != 0 || errs != "git uses margit for https://git.example.com\n" {
		t.Fatalf("exit %d, %q", code, errs)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.CommandContext(t.Context(), "git", "config", "--global", "--get-all", "credential.https://git.example.com.helper").Output()
	if want := "\n!" + shellQuote(exe) + " auth git-credential\n"; err != nil || string(out) != want {
		t.Errorf("helpers %q, %v, want %q", out, err, want)
	}
	if out, err := exec.CommandContext(t.Context(), "git", "config", "--global", "--get-all", "credential.https://other.example.helper").Output(); err != nil || string(out) != "store\n" {
		t.Errorf("other host's helpers %q, %v", out, err)
	}
	// Running it again leaves the same two values.
	if code, _, _ := runIn(t, dir, nil, "auth", "setup-git"); code != 0 {
		t.Fatalf("second run: exit %d", code)
	}
	if out, _ := exec.CommandContext(t.Context(), "git", "config", "--global", "--get-all", "credential.https://git.example.com.helper").Output(); strings.Count(string(out), "\n") != 2 {
		t.Errorf("after a second run %q", out)
	}
}

func TestShellQuote(t *testing.T) {
	for in, want := range map[string]string{
		"/usr/bin/margit":  "'/usr/bin/margit'",
		"/a b/it's/margit": `'/a b/it'\''s/margit'`,
	} {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q) = %q, want %q", in, got, want)
		}
		out, err := exec.CommandContext(t.Context(), "sh", "-c", "printf %s "+shellQuote(in)).Output()
		if err != nil || string(out) != in {
			t.Errorf("sh read %q back as %q, %v", in, out, err)
		}
	}
}

// FuzzParseCredential checks that every parsed value is one line of
// printable text.
func FuzzParseCredential(f *testing.F) {
	for _, seed := range []string{
		"protocol=https\nhost=git.example.com\n\n", "protocol=https\r\nhost=x\n", "a=b\x00c\n", "=x\n", "x\n",
		"capability[]=authtype\nwwwauth[]=Basic\n", "path=" + strings.Repeat("a", 100) + "\n", "",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, in string) {
		attrs, err := parseCredential(strings.NewReader(in))
		if err != nil {
			return
		}
		for k, vs := range attrs {
			for _, v := range vs {
				if k == "" || strings.ContainsAny(k, "=\n") || strings.ContainsAny(k+v, "\r\n\x00") || len(k)+1+len(v) > maxCredentialLine {
					t.Fatalf("parseCredential(%q): %q=%q", in, k, v)
				}
			}
		}
	})
}
