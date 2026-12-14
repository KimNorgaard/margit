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

// TestCLI drives the real margit binary against a real serve
// (docs/adr/0040-cli-commands-and-client.md).
func TestCLI(t *testing.T) {
	bin := buildCLI(t)
	addr, bucket, _, _, _ := startServe(t)
	issue := func(name, scope string) string {
		var tok strings.Builder
		if err := run(t.Context(), tokenArgs(bucket, "issue", "-token-key-dir="+tokenKeyDir, "-key-id="+tokenKeyID(t), "-name="+name, "-scope="+scope, "-ttl=1h"), &tok, io.Discard); err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(tok.String())
	}
	host := "http://" + addr
	margit := func(token string, want int, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), bin, args...)
		cmd.Env = []string{"MARGIT_HOST=" + host, "MARGIT_TOKEN=" + token}
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		code := 0
		if ee := (*exec.ExitError)(nil); errors.As(err, &ee) {
			code = ee.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		if code != want {
			t.Fatalf("margit %v: exit %d, want %d\n%s", args, code, want, stderr.String())
		}
		return stdout.String()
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
