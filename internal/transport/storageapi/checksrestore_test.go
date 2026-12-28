package storageapi_test

import (
	"context"
	"encoding/json/v2"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/admission/policy"
	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/gitexec/gitexectest"
	"github.com/KimNorgaard/margit/internal/names"
	"github.com/KimNorgaard/margit/internal/transport/hook"
	"github.com/KimNorgaard/margit/internal/transport/smarthttp"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/wal"
	"github.com/KimNorgaard/margit/internal/writedeadline"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// serveGit serves Git over HTTP from the pod that c configures, and returns its URL.
func (r *registrationEnv) serveGit(c *storageapi.Config) string {
	r.t.Helper()
	exe, err := os.Executable()
	if err != nil {
		r.t.Fatal(err)
	}

	// The path of t.TempDir can be too long for a socket on macOS.
	run, err := os.MkdirTemp("", "margit-run-")
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { _ = os.RemoveAll(run) })
	log := slog.New(slog.DiscardHandler)
	hooks, err := hook.Listen(r.t.Context(), run, exe, log)
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { _ = hooks.Close() })
	git := gitexectest.Runner()
	git.Hooks = hooks.HooksDir()
	srv := httptest.NewUnstartedServer(smarthttp.New(smarthttp.Config{
		Guard: c.Guard, Names: names.NewCache(c.Store), Cache: c.Cache, WAL: c.WAL, Hooks: hooks, Git: git, SpoolDir: run,
		Authn: c.Authn, Authz: c.Authz, Admit: policy.New(c.Authz), Refs: policy.RefChecker{}, Log: log,
		MaxPushes: 1, ReadSlots: c.ReadSlots,
	}))
	srv.Config.ConnContext = writedeadline.ConnContext
	srv.Start()
	r.t.Cleanup(srv.Close)
	return srv.URL
}

// clientGit runs a git client in dir that authenticates with token.
func clientGit(t *testing.T, dir, token string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.CommandContext(context.WithoutCancel(t.Context()), "git", append([]string{"-c", "http.extraHeader=Authorization: Bearer " + token}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// TestRequiredChecksRestore is the restore test of docs/adr/0098-required-status-checks.md.
// Every required check has a success from before the backup, and the push is a
// fast-forward by an admin to a branch that needs no approvals, so only the required
// checks can refuse it.
func TestRequiredChecksRestore(t *testing.T) {
	m := newMergeEnv(t)
	const admin = "person"
	running := m.checking(nil)
	if _, err := m.registrar().WAL.SetRefPolicy(t.Context(), wal.Actor{}, m.repoID, read(t, m.env, m.repoID), "", largestRules()); err != nil {
		t.Fatal(err)
	}
	isRelease := func(r storageapiv1.RefPolicyRule) bool { return string(r.RefRaw) == releaseRef }
	getPolicy := func(e *env) (p storageapiv1.RefPolicy, body string) {
		t.Helper()
		res := e.do("GET", policyPath, admin, "")
		res.decode(t, http.StatusOK, &p)
		return p, string(res.body)
	}

	before, _ := getPolicy(running)
	release := slices.IndexFunc(before.Rules, isRelease)
	required := *before.Rules[release].RequiredChecks
	var last fields
	var seq uint64
	for i, c := range required {
		last = m.report(i+1, 0, "success").with("commit", m.source).with("context", c.Context)
		seq = m.recorded(c.Context, sendJSON(running, checksPath, "ci", last), last)
	}
	backup := read(t, m.env, m.repoID).Manifest

	// The restore loses this success, so without the new marker it could be recorded again.
	delayed := last.with("id", operation(len(required)+1)).with("after", seq)
	m.recorded("success before the restore", sendJSON(running, checksPath, "ci", delayed), delayed)
	m.restore(m.repoID, backup)

	// The pre-receive hook compares real paths, so serve resolves the cache's too.
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var gitURL string
	restored := m.pod(restoredMarker, func(c *storageapi.Config) {
		c.Authn, c.Cache = reporters, cache.New(dir, m.s, c.Guard, cache.Options{})
		gitURL = m.serveGit(c)
	})
	refuseDelayed := func(name string) {
		t.Helper()
		m.unchanged(name, func() {
			checkCode(t, name, sendJSON(restored, checksPath, "ci", delayed), http.StatusConflict, "check_refused")
		})
	}
	refuseDelayed("delayed success before the renewal")

	noted, body := getPolicy(restored)
	if r := restored.do("PUT", policyPath, admin, body); r.status != http.StatusOK {
		t.Fatalf("PUT of the GET result: status %d: %s", r.status, r.body)
	}
	renewed, _ := getPolicy(restored)
	if *renewed.Revision == *noted.Revision || !reflect.DeepEqual(renewed.Rules, noted.Rules) {
		t.Errorf("revision %q after %q, want the same rules under a new one", *renewed.Revision, *noted.Revision)
	}
	refuseDelayed("delayed success after the renewal")

	work := filepath.Join(t.TempDir(), "work")
	if out, err := clientGit(t, "", admin, "clone", "-q", "--no-checkout", gitURL+"/acme/app", work); err != nil {
		t.Fatalf("clone: %v\n%s", err, out)
	}
	push := func() (string, error) {
		t.Helper()
		return clientGit(t, work, admin, "push", "origin", m.source+":"+releaseRef)
	}
	m.unchanged("push with required checks", func() {
		if out, err := push(); err == nil || !strings.Contains(out, `"`+releaseRef+`" moves only through a merge`) {
			t.Errorf("push with required checks = %v, %s, want a refusal by the ref policy", err, out)
		}
	})

	renewed.Rules[release].RequiredChecks = nil
	without, err := json.Marshal(renewed)
	if err != nil {
		t.Fatal(err)
	}
	if r := restored.do("PUT", policyPath, admin, string(without)); r.status != http.StatusOK {
		t.Fatalf("PUT without the checks: status %d: %s", r.status, r.body)
	}
	if out, err := push(); err != nil {
		t.Fatalf("push without required checks: %v\n%s", err, out)
	}
	if got := m.release(); got != m.source {
		t.Errorf("the branch is at %s, want %s", got, m.source)
	}
}
