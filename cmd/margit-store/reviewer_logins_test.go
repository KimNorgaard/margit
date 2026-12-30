package main

import (
	"bytes"
	"context"
	"database/sql"
	"html"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/authn"
	"github.com/KimNorgaard/margit/internal/forge/profiles"
	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/internal/forge/reviewers"
	"github.com/KimNorgaard/margit/internal/reviewindex"
	"github.com/KimNorgaard/margit/internal/transport/storageapi"
	"github.com/KimNorgaard/margit/internal/transport/webui"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	"github.com/KimNorgaard/margit/pkg/api/reviewdigest"
	"github.com/KimNorgaard/margit/pkg/client"
)

// reviewerForms adds the pages and forms to list oneself, search and assign to a forge pod.
func reviewerForms(t *testing.T, db *sql.DB) func(*webui.Auth) {
	t.Helper()
	handles, err := profiles.NewHandles("", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	return func(a *webui.Auth) {
		a.AssignProfile = func(ctx context.Context, account string, claims map[string]any) error {
			_, err := handles.Assign(ctx, db, account, claims)
			return err
		}
		a.ListReviewer = func(ctx context.Context, c *client.Client, p webui.ListingPost) error {
			return reviewers.PostListing(ctx, db, c, reviewers.ListingPost(p))
		}
		a.ReadReviewers = func(ctx context.Context, c *client.Client, q webui.ReviewerQuery) ([]string, string, error) {
			return reviewers.ReadSessionPage(ctx, db, c, forgeSecret(3), reviewers.PageRequest(q))
		}
		a.AssignReviewer = func(ctx context.Context, c *client.Client, p webui.AssignmentPost) error {
			return reviewers.PostAssignment(ctx, db, c, forgeSecret(3), reviewers.AssignmentPost(p))
		}
	}
}

// Check the profile before the second sign-in can retry a missed assignment.
func (h *reviewHost) reviewerLogins(forge http.Handler, db *sql.DB, person string) (account, handle string, logins []*http.Cookie) {
	h.t.Helper()
	first := signIn(h.t, forge, forge)
	account = h.binding(person).GetAccountId()
	handle, err := profiles.Lookup(h.t.Context(), db, account)
	if err != nil {
		h.t.Fatalf("profile after first sign-in: %v", err)
	}
	second := signIn(h.t, forge, forge)
	if first.Value == second.Value {
		h.t.Fatal("both logins have one session")
	}
	return account, handle, []*http.Cookie{first, second}
}

// openApproval follows the link on the page of pull to storage, which has a sign-in of
// its own, and returns the page to approve.
func (h *reviewHost) openApproval(forge http.Handler, pull string, session *http.Cookie) (*http.Cookie, *margitv1.ReviewConfirmation, reply) {
	h.t.Helper()
	m := approveLink.FindStringSubmatch(browse(h.t, forge, pull, nil, session).Body.String())
	if m == nil {
		h.t.Fatal("the pull request has no link to approve")
	}
	target, ok := strings.CutPrefix(html.UnescapeString(m[1]), storageOrigin+"/")
	if !ok {
		h.t.Fatalf("link to %s, want %s", m[1], storageOrigin)
	}
	callback := h.followApproval(h.srv.URL+"/"+target, h.srv)
	c, rc := h.confirmed(callback)
	return c, rc, h.get(h.srv.URL+callback.location, c)
}

// countReviewers returns how many approvals of pr's version count for a merge by its
// opener, by the account states of cfg's pod. earlier are the commits that the version
// proposes besides its source commit.
func (h *reviewHost) countReviewers(cfg storageapi.Config, pr pulls.PullRequest, earlier ...string) int {
	h.t.Helper()
	b := &margitv1.MergeBinding{
		OperationId: "01ARYZ6S41TSV4RRFFQ69G5FA3", Marker: sessionMarker, ForgeClientId: "forge",
		RepoId: h.repo, PullRequestId: pr.ID, VersionId: pr.Version.ID,
		SourceRef: []byte(pr.Version.SourceRef), TargetRef: []byte(pr.Version.TargetRef), SourceOid: h.dev, TargetOid: h.main, MergeBase: h.main,
		ActorAccountId: pr.Opener.AccountID, ActorSubject: pr.Opener.Subject,
	}
	b.RequestDigest = reviewdigest.Merge(b)
	m := h.read().Manifest
	review, err := reviewindex.EvaluateMerge(h.t.Context(), h.st, reviewindex.Tree{RepoID: h.repo, ManifestVersion: m.GetSchemaVersion(), Review: m.GetReview()}, b, append(earlier, h.dev))
	if err != nil {
		h.t.Fatal(err)
	}
	n, err := cfg.AccountStates.CountApprovals(h.t.Context(), review)
	if err != nil {
		h.t.Fatal(err)
	}
	return n
}

// alice has two independent logins, each with its own session cookies. The test drives
// them through the HTTP handlers and runs no browser. In each login she assigns herself
// to carol's pull request and approves the same version, with forms of their own. All
// four requests succeed, and leave one assignment and one reviewer who counts for a
// merge. An approval by dave then makes it two.
//
// Both logins have one issuer and sub, because the account directory binds one subject
// to an account. The test counts as a merge does, but sends no merge.
// See docs/adr/0084-reviewer-search-and-assignment.md.
func TestReviewerTwoLogins(t *testing.T) {
	db := newForgeDatabase(t)
	h := newReviewHost(t, "alice")

	// The pod also accepts the forge's secret for the active accounts route.
	var cfg storageapi.Config
	o := h.options(h.b, h.st, func(c *storageapi.Config) { cfg = *c })
	setup := o.setup
	o.setup = func(f *authSetup) {
		setup(f)
		f.reviewerSecrets = [][]byte{bytes.Repeat([]byte{3}, 32)}
	}
	h.srv = policyPod(t, h.idp, h.st, o)
	pr := h.openRegistered(db)
	pull := "/acme/app/pulls/" + pr.ID

	forge, _ := registeringForge(t, h.registerPod, db, [32]byte{2}, reviewerForms(t, db))
	person := "alice"
	h.idp.subject = func(string) string { return person }
	alice, handle, logins := h.reviewerLogins(forge, db, person)
	subject := authn.HumanSubject(h.idp.URL, person)

	post := func(name, path string, form url.Values, session *http.Cookie) {
		t.Helper()
		if w := browse(t, forge, path, form, session); w.Code != http.StatusSeeOther {
			t.Fatalf("%s: status %d, want 303\n%s", name, w.Code, w.Body)
		}
	}
	const listing = "/acme/app/reviewers"
	post("list", listing, wantForm(t, "listing", browse(t, forge, listing, nil, logins[0]), http.StatusOK, listing), logins[0])

	// Both logins fetch their form before either sends one.
	assigned := pull + "/reviewers"
	forms := make([]url.Values, len(logins))
	for i, session := range logins {
		forms[i] = wantForm(t, "search", browse(t, forge, assigned+"?q="+handle, nil, session), http.StatusOK, assigned)
	}
	for i, session := range logins {
		post("assign", assigned, forms[i], session)

		// The second request has a result of its own, which kept the assignment.
		var operation, account, by string
		if err := db.QueryRowContext(t.Context(), `
SELECT assignment_operation, assignment_account_id, convert_from(assignment_subject, 'UTF8')
FROM margit_collaboration.idempotency_keys
WHERE repository_id = $1 AND account_id = $2 AND idempotency_key = $3`,
			h.repo, alice, forms[i].Get("idempotency_key")).Scan(&operation, &account, &by); err != nil {
			t.Fatal(err)
		}
		if want := []string{"assign", "keep"}[i]; operation != want || account != alice || by != subject {
			t.Errorf("login %d: recorded %q of %q by %q, want %q of %q by %q", i, operation, account, by, want, alice, subject)
		}
	}
	for i, session := range logins {
		page := browse(t, forge, assigned, nil, session)
		if n := strings.Count(page.Body.String(), "<li><span>"); page.Code != http.StatusOK || n != 1 || !strings.Contains(page.Body.String(), "<li><span>"+handle+"</span>") {
			t.Errorf("login %d: status %d with %d assigned reviewers, want only alice\n%s", i, page.Code, n, page.Body)
		}
	}
	var assignments int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM margit_collaboration.reviewer_assignments`).Scan(&assignments); err != nil {
		t.Fatal(err)
	}
	if assignments != 1 {
		t.Errorf("%d assignments, want 1", assignments)
	}

	counted := func() int {
		t.Helper()
		return h.countReviewers(cfg, pr)
	}
	if n := counted(); n != 0 {
		t.Fatalf("%d reviewers count before an approval, want 0", n)
	}

	// Both logins fetch their form before either sends one, because a page has no form
	// once an approval counts.
	want, submits := make([]string, len(logins)), make([]func(), len(logins))
	confirmations := make([]*margitv1.ReviewConfirmation, len(logins))
	for i, session := range logins {
		c, rc, page := h.openApproval(forge, pull, session)
		confirmations[i] = rc
		want[i] = strings.Join([]string{pr.ID, pr.Version.ID, alice, subject, rc.GetOperationId(), rc.GetTokenId()}, " ")
		submits[i] = func() {
			t.Helper()
			if r := h.submit(h.srv, c, approvalFields(page)); r.status != http.StatusOK {
				t.Fatalf("login %d: approve: %d\n%s", i, r.status, r.body)
			}
		}
	}
	if confirmations[0].GetOperationId() == confirmations[1].GetOperationId() {
		t.Error("both approvals have one operation ID")
	}
	if confirmations[0].GetTokenId() == confirmations[1].GetTokenId() {
		t.Error("both approvals have one token ID")
	}
	for i, submit := range submits {
		submit()

		// The log has an entry for each approval so far.
		approvals := h.approvals()
		got := make([]string, len(approvals))
		for j, e := range approvals {
			a := e.GetApprove()
			got[j] = strings.Join([]string{a.GetPullRequestId(), a.GetVersionId(), e.GetActorAccountId(), e.GetActor(), a.GetOperationId(), e.GetActorTokenId()}, " ")
		}
		if !slices.Equal(got, want[:i+1]) {
			t.Errorf("login %d: the log's %d approvals do not match the %d confirmed so far", i, len(got), i+1)
		}
		if n := counted(); n != 1 {
			t.Errorf("login %d: %d reviewers count, want 1", i, n)
		}
	}

	person = "dave"
	c, _, page := h.openApproval(forge, pull, signIn(t, forge, forge))
	if r := h.submit(h.srv, c, approvalFields(page)); r.status != http.StatusOK {
		t.Fatalf("dave: approve: %d\n%s", r.status, r.body)
	}
	if n := counted(); n != 2 {
		t.Errorf("%d reviewers count after dave's approval, want 2", n)
	}
}
