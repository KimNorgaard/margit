//go:build e2e

package main

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// buildCLI builds the margit binary into a temporary directory.
func buildCLI(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "margit")
	out, err := exec.CommandContext(t.Context(), "go", "build", "-o", bin, "../margit").CombinedOutput()
	if err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return bin
}

// runCLI runs the margit binary at bin against host with token.
func runCLI(t *testing.T, bin, host, token string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), bin, args...)
	home := t.TempDir()
	cmd.Env = []string{"MARGIT_HOST=" + host, "MARGIT_TOKEN=" + token, "HOME=" + home, "XDG_CONFIG_HOME=" + filepath.Join(home, ".config")}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	if ee := (*exec.ExitError)(nil); errors.As(err, &ee) {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return code, out.String(), errb.String()
}

// storeToken issues a token with margit-store token issue.
func storeToken(t *testing.T, bucket, name, scope string) string {
	t.Helper()
	var tok strings.Builder
	if err := run(t.Context(), tokenArgs(bucket, "issue", "-token-key-dir="+tokenKeyDir, "-key-id="+tokenKeyID(t), "-name="+name, "-scope="+scope, "-ttl=1h"), &tok, io.Discard); err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(tok.String())
}

// TestCLI drives the real margit binary against a real serve
// (docs/adr/0040-cli-commands-and-client.md).
func TestCLI(t *testing.T) {
	bin := buildCLI(t)
	addr, bucket, _, _, _ := startServe(t)
	issue := func(name, scope string) string { return storeToken(t, bucket, name, scope) }
	host := "http://" + addr
	margit := func(token string, want int, args ...string) string {
		t.Helper()
		code, stdout, stderr := runCLI(t, bin, host, token, args...)
		if code != want {
			t.Fatalf("margit %v: exit %d, want %d\n%s", args, code, want, stderr)
		}
		return stdout
	}
	// Organizations need host:admin, and repositories need admin on their
	// organization.
	admin := issue("admin", "host:admin")
	margit(admin, 0, "org", "create", "acme")
	if out := margit(admin, 0, "org", "view", "acme"); !strings.Contains(out, "name:  acme") {
		t.Errorf("org view:\n%s", out)
	}
	admin = issue("acme", "acme/*:admin")
	margit(admin, 0, "repo", "create", "acme/app")
	margit(admin, 0, "repo", "create", "acme/web", "--default-branch", "refs/heads/dev")
	margit(admin, 1, "repo", "create", "acme/app")

	var repos []storageapiv1.Repository
	if err := json.Unmarshal([]byte(margit(admin, 0, "repo", "list", "acme", "--json")), &repos); err != nil {
		t.Fatal(err)
	}
	if len(repos) != 2 || repos[0].Name != "app" || repos[1].DefaultBranch != "refs/heads/dev" {
		t.Errorf("repo list: %+v", repos)
	}

	// The repository is private, so an anonymous caller can't see it until
	// it is public.
	margit("", 1, "repo", "view", "acme/app")
	if out := margit(admin, 0, "repo", "edit", "acme/app", "--visibility", "public"); !strings.Contains(out, "visibility:      public") {
		t.Errorf("repo edit:\n%s", out)
	}
	var r storageapiv1.Repository
	if err := json.Unmarshal([]byte(margit("", 0, "repo", "view", "acme/app", "--json")), &r); err != nil || r.Visibility != "public" {
		t.Errorf("anonymous repo view: %+v, %v", r, err)
	}
	if out, err := git(t, t.TempDir(), "ls-remote", host+"/acme/app.git"); err != nil {
		t.Errorf("anonymous ls-remote of a public repository: %v\n%s", err, out)
	}
}

// TestCLIAdmin issues and revokes tokens and runs verify and usage through
// the real margit binary.
func TestCLIAdmin(t *testing.T) {
	bin := buildCLI(t)
	addr, bucket, _, _, _ := startServe(t, "-token-issue-key-id="+tokenKeyID(t))
	host := "http://" + addr
	margit := func(token string, want int, args ...string) (string, string) {
		t.Helper()
		code, stdout, stderr := runCLI(t, bin, host, token, args...)
		if code != want {
			t.Fatalf("margit %v: exit %d, want %d\n%s", args, code, want, stderr)
		}
		return stdout, stderr
	}
	admin := storeToken(t, bucket, "admin", "host:admin")
	margit(admin, 0, "org", "create", "acme")
	acme, _ := margit(admin, 0, "admin", "token", "issue", "--name", "acme", "--scope", "acme/*:admin", "--ttl", "1h")
	acme = strings.TrimSpace(acme)
	margit(acme, 0, "repo", "create", "acme/app")

	reader, info := margit(admin, 0, "admin", "token", "issue", "--name", "reader", "--scope", "acme/*:read", "--ttl", "1h")
	reader = strings.TrimSpace(reader)
	id, _, ok := strings.Cut(strings.TrimPrefix(info, "id "), ",")
	if !ok || !strings.HasPrefix(reader, "mgt_") {
		t.Fatalf("issue printed %q and %q", reader, info)
	}
	margit(reader, 0, "repo", "view", "acme/app")
	// host:admin tokens come only from margit-store token issue.
	margit(admin, 1, "admin", "token", "issue", "--name", "root", "--scope", "host:admin", "--ttl", "1h")
	if out, _ := margit(admin, 0, "admin", "token", "revoke", "--id", id); out != "revoked "+id+"\n" {
		t.Errorf("revoke --id printed %q", out)
	}
	// Each pod revalidates its revocation cache within token.MaxStale.
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(500 * time.Millisecond) {
		if code, _, _ := runCLI(t, bin, host, reader, "repo", "view", "acme/app"); code == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the revoked token still reads the repository")
		}
	}
	if out, _ := margit(admin, 0, "admin", "token", "revoke", "--subject", "serviceaccount:acme"); !strings.HasPrefix(out, "tokens of serviceaccount:acme issued after ") {
		t.Errorf("revoke --subject printed %q", out)
	}

	if out, _ := margit(admin, 0, "admin", "verify", "acme/app"); !strings.Contains(out, "problems:     0") {
		t.Errorf("verify:\n%s", out)
	}
	if out, _ := margit(admin, 0, "admin", "verify", "--git", "acme/app"); !strings.Contains(out, "git checked:  true") {
		t.Errorf("verify --git:\n%s", out)
	}
	var u storageapiv1.Usage
	if out, _ := margit(admin, 0, "admin", "usage", "acme/app", "--json"); json.Unmarshal([]byte(out), &u) != nil {
		t.Errorf("usage: %q", out)
	}
	margit(reader, 1, "admin", "usage", "acme/app")
}
