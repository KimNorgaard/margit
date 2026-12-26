package main

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
)

// TestServeReviewersPage reads and searches reviewers in the browser, with the
// flag of the forms on and off.
func TestServeReviewersPage(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	db, file := newTestDatabase(t)
	if out, err := runDatabase(t, "bootstrap", "-database-dsn-file="+file); err != nil {
		t.Fatal(out)
	}
	const subject = "oidc-0123456789abcdef0123456789abcdef:sentinel"
	open := func(repositoryID, key string) string {
		t.Helper()
		pr, err := pulls.Open(t.Context(), db, pulls.OpenRequest{
			RepositoryID: repositoryID, Opener: pulls.Actor{AccountID: testAccount, Subject: subject}, IdempotencyKey: key, Title: "Add search",
			SourceRef: "refs/heads/topic", TargetRef: "refs/heads/main",
			SourceOID: strings.Repeat("1", 40), TargetOID: strings.Repeat("2", 40), MergeBaseOID: strings.Repeat("3", 40),
		})
		if err != nil {
			t.Fatal(err)
		}
		return pr.ID
	}
	pr, foreign := open(otherAccount, "open"), open(testAccount, "foreign")
	const assigned, listed, expired = "01JT0000000000000000000000", "01JV0000000000000000000000", "01JW0000000000000000000000"
	for account, handle := range map[string]string{assigned: "zz_assigned", listed: "zz_listed", expired: "zz_expired", suspendedAccount: "zz_suspended"} {
		if _, err := db.ExecContext(t.Context(), `INSERT INTO margit_collaboration.profiles (account_id, handle) VALUES ($1, $2)`, account, handle); err != nil {
			t.Fatal(err)
		}
	}
	for account, age := range map[string]string{listed: "1 hour", suspendedAccount: "1 hour", expired: "-1 hour"} {
		if _, err := db.ExecContext(t.Context(), `
INSERT INTO margit_collaboration.reviewer_listings (repository_id, account_id, acting_subject, expires_at)
VALUES ($1, $2, $3, now() + $4::interval)`, otherAccount, account, []byte(subject), age); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{assigned, suspendedAccount} {
		if _, err := db.ExecContext(t.Context(), `
INSERT INTO margit_collaboration.reviewer_assignments (repository_id, pull_request_id, account_id, assigner_account_id, assigner_subject)
VALUES ($1, $2, $3, $4, $5)`, otherAccount, pr, id, testAccount, []byte(subject)); err != nil {
			t.Fatal(err)
		}
	}

	p := newIdP(t)
	args := append(flags(authArgs(t, p.URL)), "-storage-url="+commentStorage(t, p).URL, "-database-dsn-file="+file,
		"-reviewer-secret-file="+writeFile(t, keyText(4)))
	base, stop := startForge(t, append(slices.Clone(args), "-browser-pull-requests"))
	session := wantSignIn(t, p, base, "login-1", "kn@netic.dk")
	path := "/acme/app/pulls/" + pr
	want := func(path string, status int, handles ...string) {
		t.Helper()
		got, body := getPage(t, base, path, session)
		var found []string
		for _, handle := range []string{"zz_assigned", "zz_expired", "zz_listed", "zz_suspended"} {
			if strings.Contains(body, handle) {
				found = append(found, handle)
			}
		}
		if got != status || !slices.Equal(found, handles) {
			t.Errorf("%s: status %d and %q, want %d and %q:\n%s", path, got, found, status, handles, body)
		}
		for _, private := range []string{testAccount, assigned, listed, suspendedAccount, "sentinel", "mgt_"} {
			if strings.Contains(body, private) {
				t.Errorf("%s shows %q:\n%s", path, private, body)
			}
		}
	}
	if _, body := getPage(t, base, path, session); !strings.Contains(body, `<a href="`+path+`/reviewers">Reviewers</a>`) {
		t.Errorf("no link to the reviewers in:\n%s", body)
	}
	want(path, http.StatusOK)

	// A suspended reviewer stays assigned, but no search finds them.
	want(path+"/reviewers", http.StatusOK, "zz_assigned", "zz_suspended")
	want(path+"/reviewers?q=", http.StatusOK, "zz_listed")
	want(path+"/reviewers?q=zz", http.StatusOK, "zz_listed")
	for _, unseen := range []string{"zz_s", "zz_e", "zz_a", "zz_n"} {
		want(path+"/reviewers?q="+unseen, http.StatusOK)
	}
	want(path+"/reviewers?q=ZZ", http.StatusUnprocessableEntity)
	want(path+"/reviewers?q=zz&cursor=ZZ", http.StatusNotFound)
	for _, id := range []string{foreign, otherAccount} {
		status, body := getPage(t, base, "/acme/app/pulls/"+id+"/reviewers?q=", session)
		if status != http.StatusNotFound || strings.Contains(body, "zz_") {
			t.Errorf("another pull request: status %d, want 404 and no handle:\n%s", status, body)
		}
	}
	for _, query := range []string{"", "?q="} {
		want("/acme/unreadable/pulls/"+pr+"/reviewers"+query, http.StatusNotFound)
	}
	log := stop()
	wantCleanLog(t, log)
	if strings.Contains(log, "zz") {
		t.Errorf("the log has a handle or a search:\n%s", log)
	}

	base, stop = startForge(t, args)
	want(path+"/reviewers", http.StatusNotFound)
	wantCleanLog(t, stop())
}
