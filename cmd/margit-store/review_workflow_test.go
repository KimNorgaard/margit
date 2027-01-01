package main

import (
	"bytes"
	"errors"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/admission/policy"
	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/cache"
	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/requestid"
	"github.com/KimNorgaard/margit/internal/signing/signingtest"
	"github.com/KimNorgaard/margit/internal/transport/smarthttp"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/wal"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

// serveGit serves Git over HTTP with a cache of its own and otherwise the parts of a pod's
// Storage API, and returns the URL of acme/app.
func (h *reviewHost) serveGit(cfg storageapi.Config) string {
	h.t.Helper()
	srv := httptest.NewServer(requestid.Middleware(smarthttp.New(h.gitConfig(cfg))))
	h.t.Cleanup(srv.Close)
	return srv.URL + "/acme/app.git"
}

func (h *reviewHost) gitConfig(cfg storageapi.Config) smarthttp.Config {
	t := h.t
	t.Helper()

	// The path of the hook's socket can have at most 104 bytes on macOS.
	run, err := os.MkdirTemp("", "margit-run-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(run) })
	hooks, git, err := startGit(t.Context(), run, gitLimits{maxCPU: time.Hour, maxMemory: 4 << 30}, nil, cfg.Log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hooks.Close() })

	// git reports resolved paths to the hook, and macOS has a symlink in its temporary path.
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return smarthttp.Config{
		Guard: cfg.Guard, Names: cfg.Names, Cache: cache.New(dir, h.st, cfg.Guard, cache.Options{}), WAL: cfg.WAL, Hooks: hooks, Git: git, SpoolDir: run,
		Authn: cfg.Authn, Authz: cfg.Authz, Admit: policy.New(cfg.Authz), Refs: policy.RefChecker{}, Log: cfg.Log,
		MaxPushes: 1, ReadSlots: cfg.ReadSlots,
	}
}

// gitClone runs git in a working directory with one person's token.
type gitClone struct {
	t   *testing.T
	dir string
	env []string
}

func gitWorkdir(t *testing.T, tok string) *gitClone {
	t.Helper()

	// The token is only in git's environment, so no URL, argument or failure message has it.
	// Inherited variables of git could trace it or name another repository.
	env := slices.DeleteFunc(os.Environ(), func(v string) bool { return strings.HasPrefix(v, "GIT_") })
	env = append(env, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
		"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0=Authorization: Bearer "+tok)
	return &gitClone{t: t, dir: t.TempDir(), env: env}
}

func cloneBranch(t *testing.T, remote, tok, branch string) *gitClone {
	t.Helper()
	c := gitWorkdir(t, tok)
	c.must("clone", "-q", "--single-branch", "--branch", branch, remote, ".")
	return c
}

func (c *gitClone) run(args ...string) (string, error) {
	cmd := exec.CommandContext(c.t.Context(), "git", args...)
	cmd.Dir, cmd.Env = c.dir, c.env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// must returns the output of a command that has to succeed.
func (c *gitClone) must(args ...string) string {
	c.t.Helper()
	out, err := c.run(args...)
	if err != nil {
		c.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return out
}

// checkDirectPush pushes dev to main, which the ref policy has to refuse, and then the same
// commit to a branch without a rule, which shows that tok can push.
func (h *reviewHost) checkDirectPush(remote, tok string) {
	t := h.t
	t.Helper()
	c := cloneBranch(t, remote, tok, "dev")
	if got := strings.TrimSpace(c.must("rev-parse", "HEAD")); got != h.dev {
		t.Fatalf("cloned dev at %s, want %s", got, h.dev)
	}
	before := h.read().Version
	out, err := c.run("push", "origin", "dev:refs/heads/main")
	if err == nil || !strings.Contains(out, "the ref policy refuses the push") || !strings.Contains(out, "moves only through a merge") {
		t.Fatalf("direct push to main: %v, want a refusal by the ref policy\n%s", err, out)
	}
	if h.read().Version != before || h.target() != h.main {
		t.Fatalf("the refused push changed the manifest, with main at %s", h.target())
	}
	c.must("push", "-q", "origin", "dev:refs/heads/unprotected")
}

// One pull request goes from a protected branch to a settled merge. carol pushes a
// commit to dev with git. main requires two approvals and a check, so it refuses dave's direct
// push. dave opens the pull request with the form and can't approve it. The search finds
// alice once she has listed herself. She assigns herself and approves in two logins, and
// counts once. Only after CI passes and bob approves can dave merge. Storage commits it and
// the forge settles it. A new clone of main then has carol's commit.
//
// The test wires the handlers directly and runs no browser. See docs/review-workflow.md, B7.
func TestReviewWorkflow(t *testing.T) {
	db := newForgeDatabase(t)
	h := emptyReviewHost(t)
	person := "carol"
	h.idp.subject = func(string) string { return person }
	var cfg storageapi.Config
	o := h.mergeOptions(h.b)
	o.keep(new(*authSetup), &cfg)
	setup := o.setup
	o.setup = func(s *authSetup) {
		setup(s)
		s.reviewerSecrets = [][]byte{bytes.Repeat([]byte{3}, 32)}
	}
	h.srv = policyPod(t, h.idp, h.st, o)
	api, storage := h.srv, client.New(h.srv.URL, nil, h.srv.Client())
	forge, _ := mergingForge(t, h.registerPod, db, [32]byte{2}, reviewerForms(t, db))
	h.recoverMerges(db)
	page := func(target string, session *http.Cookie) string {
		t.Helper()
		w := browse(t, forge, target, nil, session)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: status %d\n%s", target, w.Code, w.Body)
		}
		return w.Body.String()
	}
	post := func(target string, form url.Values, session *http.Cookie) {
		t.Helper()
		if w := browse(t, forge, target, form, session); w.Code != http.StatusSeeOther {
			t.Fatalf("POST %s: status %d, want 303\n%s", target, w.Code, w.Body)
		}
	}

	// carol creates the branches before main is protected.
	signIn(t, forge, forge)
	remote := h.serveGit(cfg)
	pusher, _ := accountToken(t, authn.HumanSubject(h.idp.URL, "carol"), time.Now(), "acme/app:write")
	initial := gitWorkdir(t, pusher)
	initial.must("init", "-q", "-b", "main")
	initial.must("commit", "-q", "--allow-empty", "-m", "Start main")
	h.main = strings.TrimSpace(initial.must("rev-parse", "HEAD"))
	initial.must("checkout", "-q", "-b", "dev")
	initial.must("commit", "-q", "--allow-empty", "-m", "Start development")
	h.dev = strings.TrimSpace(initial.must("rev-parse", "HEAD"))
	initial.must("push", "-q", remote, "main", "dev")

	// An admin protects main.
	admin, _ := accountToken(t, adminAccount, time.Now(), "acme/app:admin")
	put, err := http.NewRequestWithContext(t.Context(), http.MethodPut, api.URL+"/-/api/v1/repos/acme/app/ref-policy", strings.NewReader(
		`{"revision": "", "rules": [{"ref_raw": "cmVmcy9oZWFkcy9tYWlu", "required_approvals": 2, "required_checks": [{"context": "ci/build", "reporter": "serviceaccount:ci"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	put.Header.Set("Authorization", "Bearer "+admin)
	put.Header.Set("Content-Type", "application/json")
	if r := send(t, api, put); r.status != http.StatusOK {
		t.Fatalf("set the ref policy: %d %s", r.status, r.body)
	}

	// The first sign-in gives dave the account that his token needs.
	person = "dave"
	dave := signIn(t, forge, forge)
	opener := pulls.Actor{AccountID: h.binding("dave").GetAccountId(), Subject: authn.HumanSubject(h.idp.URL, "dave")}
	writer, _ := accountToken(t, opener.Subject, time.Now(), "acme/app:write")

	// carol pushes, so that dave is refused as the opener and not as an introducer.
	const file, content = "search.txt", "search\n"
	work := cloneBranch(t, remote, pusher, "dev")
	if err := os.WriteFile(filepath.Join(work.dir, file), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	work.must("add", file)
	work.must("commit", "-q", "-m", "Add search")
	work.must("push", "-q", "origin", "dev")
	seeded := h.dev
	h.dev = strings.TrimSpace(work.must("rev-parse", "HEAD"))
	refs := h.read().Manifest.GetEntries()
	_, pushed, err := wal.Read(t.Context(), h.st, signingtest.Verifier(t, fake.New(nil)), h.repo, refs[len(refs)-1])
	if err != nil {
		t.Fatal(err)
	}
	carol := h.binding("carol").GetAccountId()
	if pushed.GetPush() == nil || pushed.GetActorAccountId() != carol || carol == opener.AccountID {
		t.Fatalf("last entry %v, want a push by carol %s, who is not dave %s", pushed, carol, opener.AccountID)
	}
	h.checkDirectPush(remote, writer)

	pr := h.openRegistered(db)
	if v := pr.Version; v.SourceOID != h.dev || v.TargetOID != h.main || v.MergeBaseOID != h.main {
		t.Fatalf("opened with source %s, target %s and merge base %s, want carol's commit %s on %s", v.SourceOID, v.TargetOID, v.MergeBaseOID, h.dev, h.main)
	}
	pull := "/acme/app/pulls/" + pr.ID
	if pr.Opener != opener || opener.AccountID == carol {
		t.Fatalf("opened by %+v, want dave %+v, who pushed no commit", pr.Opener, opener)
	}

	// Storage's page has no form for the opener, and the Storage API refuses his approval.
	before := h.read().Version
	if _, _, own := h.openApproval(forge, pull, dave); own.status != http.StatusOK || !strings.Contains(own.body, "the reviewer opened the pull request") || strings.Contains(own.body, "<form") {
		t.Errorf("dave's page to approve: %d, want the refusal of the opener and no form\n%s", own.status, own.body)
	}
	_, err = storage.WithToken(writer).ApproveVersion(t.Context(), "acme", "app", client.Approval{
		PullRequestID: pr.ID, VersionID: pr.Version.ID, ReviewerAccountID: opener.AccountID,
		Request: storageapiv1.ApproveRequest{
			RepositoryId: h.repo, Marker: sessionMarker, OperationId: "01ARYZ6S41TSV4RRFFQ69G5FA7", LatestWithdrawalSeq: new(uint64),
			SourceRefRaw: []byte(pr.Version.SourceRef), TargetRefRaw: []byte(pr.Version.TargetRef), SourceOid: h.dev, TargetOid: h.main, MergeBase: h.main,
		},
	})
	if e, ok := errors.AsType[*client.Error](err); !ok || e.Code != client.CodeDecisionRefused {
		t.Errorf("dave's approval: %v, want %s", err, client.CodeDecisionRefused)
	}
	if n := h.countReviewers(cfg, pr, seeded); n != 0 || h.read().Version != before {
		t.Fatalf("%d reviewers count after dave's attempts, want 0 and no commit", n)
	}

	person = "alice"
	alice, handle, logins := h.reviewerLogins(forge, db, person)

	// dave's search finds alice only once she has listed herself.
	const listing = "/acme/app/reviewers"
	assigned := pull + "/reviewers"
	search := assigned + "?q=" + handle
	if !strings.Contains(page(search, dave), "No reviewers found.") {
		t.Fatal("dave finds alice before she lists herself")
	}
	post(listing, wantForm(t, "listing", browse(t, forge, listing, nil, logins[0]), http.StatusOK, listing), logins[0])
	if got := wantForm(t, "dave's search", browse(t, forge, search, nil, dave), http.StatusOK, assigned).Get("handle"); got != handle {
		t.Fatalf("dave's search finds %q, want %q", got, handle)
	}

	// Each login gets both of its forms before either sends one.
	assigns, approves := make([]url.Values, len(logins)), make([]func() reply, len(logins))
	for i, session := range logins {
		assigns[i] = wantForm(t, "search", browse(t, forge, search, nil, session), http.StatusOK, assigned)
		c, _, shown := h.openApproval(forge, pull, session)
		approves[i] = func() reply { return h.submit(api, c, approvalFields(shown)) }
	}
	for i, session := range logins {
		post(assigned, assigns[i], session)
		if r := approves[i](); r.status != http.StatusOK {
			t.Fatalf("login %d: approve: %d\n%s", i, r.status, r.body)
		}
	}
	var assignments int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM margit_collaboration.reviewer_assignments WHERE pull_request_id = $1 AND account_id = $2`, pr.ID, alice).Scan(&assignments); err != nil {
		t.Fatal(err)
	}
	if shown := page(assigned, dave); assignments != 1 || strings.Count(shown, "<li><span>") != 1 || !strings.Contains(shown, "<li><span>"+handle+"</span>") {
		t.Errorf("%d assignments of alice, want 1, and only her on dave's page\n%s", assignments, shown)
	}
	approvals := h.approvals()
	if len(approvals) != len(logins) {
		t.Fatalf("%d approvals in the log, want one of each login", len(approvals))
	}
	for _, e := range approvals {
		if a := e.GetApprove(); e.GetActorAccountId() != alice || a.GetPullRequestId() != pr.ID || a.GetVersionId() != pr.Version.ID {
			t.Errorf("approval %v, want alice's of version %s", e, pr.Version.ID)
		}
	}
	if n := h.countReviewers(cfg, pr, seeded); n != 1 {
		t.Fatalf("%d reviewers count after both approvals, want 1", n)
	}

	// The forge shows the approval link only while the pull request is open.
	person = "bob"
	bob := signIn(t, forge, forge)
	approval, _, bobPage := h.openApproval(forge, pull, bob)

	// dave reserves the merge on the forge and follows the link to storage.
	person = "dave"
	form, ok := submittedForm(page(pull, dave), pull+"/merge", "Reserve merge")
	if !ok {
		t.Fatal("no form to reserve a merge")
	}
	post(pull+"/merge", form, dave)
	op, err := pulls.PendingBrowserMerge(t.Context(), db, h.repo, pr.ID, opener)
	if err != nil {
		t.Fatal(err)
	}
	link := confirmMergeLink.FindStringSubmatch(page(pull, dave))
	if link == nil {
		t.Fatal("no link to confirm the merge")
	}
	handoff := followMergeLink(t, forge, html.UnescapeString(link[1]), dave)
	target, ok := strings.CutPrefix(handoff.Header().Get("Location"), storageOrigin)
	if handoff.Code != http.StatusSeeOther || !ok {
		t.Fatalf("link to confirm: %d to %q, want storage's page", handoff.Code, withoutQuery(handoff.Header().Get("Location")))
	}
	callback := h.followApproval(h.srv.URL+target, h.srv)
	c := replyCookie(callback, mergeCookie)
	if callback.status != http.StatusSeeOther || c == nil {
		t.Fatalf("sign-in to merge: %d with the cookie: %t", callback.status, c != nil)
	}

	// Storage checks CI before counting approvals.
	unmerged := h.read()
	refused := h.get(h.srv.URL+callback.location, c)
	const noCheck = `"refs/heads/main" requires the check "ci/build", and "serviceaccount:ci" has reported no success for the source commit`
	if refused.status != http.StatusOK || strings.Contains(refused.body, "<form") || !strings.Contains(html.UnescapeString(refused.body), noCheck) {
		t.Fatalf("storage's page without the check: %d with a form: %t, want none because %s", refused.status, strings.Contains(refused.body, "<form"), noCheck)
	}
	if h.read().Version != unmerged.Version || h.target() != h.main {
		t.Fatalf("the refused merge changed the manifest, with main at %s", h.target())
	}
	ci, _ := accountToken(t, "serviceaccount:ci", time.Now(), "acme/app:check")
	report := func(id string, state storageapiv1.CheckState, after uint64) uint64 {
		t.Helper()
		result, err := storage.WithToken(ci).ReportCheck(t.Context(), "acme", "app", storageapiv1.CheckReport{
			RepositoryId: h.repo, Marker: sessionMarker, Commit: h.dev, Context: "ci/build", State: state, Id: id, After: &after,
		})
		if err != nil {
			t.Fatal(err)
		}
		return result.Seq
	}
	mergeForm := func() url.Values {
		t.Helper()
		confirm, ok := submittedForm(h.get(h.srv.URL+callback.location, c).body, callback.location, "Merge this version")
		if !ok || h.target() != h.main {
			t.Fatalf("storage's page after the check: has the form to merge: %t, with main at %s", ok, h.target())
		}
		return confirm
	}
	merge := func(confirm url.Values) reply {
		t.Helper()
		req := newRequest(t, http.MethodPost, h.srv.URL+callback.location, confirm)
		req.Header.Set("Origin", "null")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.AddCookie(c)
		return send(t, h.srv, req)
	}

	success := report("01ARYZ6S41TSV4RRFFQ69G5FC1", storageapiv1.CheckStateSuccess, 0)
	const oneReviewer = `"refs/heads/main" requires 2 approvals, and 1 count`
	refused = h.get(h.srv.URL+callback.location, c)
	if refused.status != http.StatusOK || strings.Contains(refused.body, "<form") || !strings.Contains(html.UnescapeString(refused.body), oneReviewer) {
		t.Fatalf("after CI passed with two logins of alice: %d, want no form because %s", refused.status, oneReviewer)
	}

	if r := h.submit(api, approval, approvalFields(bobPage)); r.status != http.StatusOK {
		t.Fatalf("bob's approval: %d", r.status)
	}

	// CI restarts while dave is reading the confirmation page.
	confirm := mergeForm()
	pending := report("01ARYZ6S41TSV4RRFFQ69G5FC2", storageapiv1.CheckStatePending, success)
	before = h.read().Version
	if r := merge(confirm); r.status != http.StatusConflict || !strings.Contains(html.UnescapeString(r.body), noCheck) {
		t.Fatalf("merge during CI rerun: %d, want 409 because %s", r.status, noCheck)
	}
	if h.read().Version != before || h.target() != h.main {
		t.Fatalf("merge during CI rerun changed the manifest, with main at %s", h.target())
	}
	report("01ARYZ6S41TSV4RRFFQ69G5FC3", storageapiv1.CheckStateSuccess, pending)
	if r := merge(mergeForm()); r.status != http.StatusOK || !strings.Contains(r.body, "<h1>Merge committed</h1>") || h.target() != h.dev {
		t.Fatalf("merge: %d with main at %s, want %s", r.status, h.target(), h.dev)
	}
	entries := h.read().Manifest.GetEntries()
	_, e, err := wal.Read(t.Context(), h.st, signingtest.Verifier(t, fake.New(nil)), h.repo, entries[len(entries)-1])
	if err != nil {
		t.Fatal(err)
	}
	if e.GetPush().GetMerge().GetOperationId() != op.Binding.OperationId || e.GetActorAccountId() != opener.AccountID {
		t.Errorf("last entry %v, want dave's merge %s", e, op.Binding.OperationId)
	}

	// The forge must discover the pending operation and settle it from storage's receipt.
	query := recoveryGuideSQL(t)
	states := make([]string, 2)
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(100 * time.Millisecond) {
		if err := db.QueryRowContext(t.Context(), query, h.repo, op.Binding.OperationId).Scan(&states[0], &states[1]); err != nil {
			t.Fatal(err)
		}
		if states[0] != "pending" || time.Now().After(deadline) {
			break
		}
	}
	if want := []string{"committed", "merged"}; !slices.Equal(states, want) || !strings.Contains(page(pull, dave), `<span class="tag">Merged</span>`) {
		t.Errorf("the rows are %q, want %q and a page that says Merged", states, want)
	}

	// The new clone has no objects of the earlier ones, so all it has comes from the server.
	reader, _ := accountToken(t, opener.Subject, time.Now(), "acme/app:read")
	merged := cloneBranch(t, remote, reader, "main")
	if got := strings.TrimSpace(merged.must("rev-parse", "HEAD")); got != h.dev {
		t.Errorf("cloned main at %s, want the merged commit %s", got, h.dev)
	}
	if got := merged.must("show", "HEAD:"+file); got != content {
		t.Errorf("%s on main has %q, want %q", file, got, content)
	}
}
