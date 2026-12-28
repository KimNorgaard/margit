package main

import (
	"context"
	"crypto/rand"
	"net/http"
	"net/url"
	"os"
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

		// Compare whole values, because random form values can contain "zz_" or
		// "mgt_".
		var found []string
		for _, handle := range []string{"zz_assigned", "zz_expired", "zz_listed", "zz_suspended"} {
			if strings.Contains(body, handle) {
				found = append(found, handle)
			}
		}
		if got != status || !slices.Equal(found, handles) {
			t.Errorf("%s: status %d and %q, want %d and %q", path, got, found, status, handles)
		}
		for _, private := range []string{testAccount, assigned, listed, expired, suspendedAccount, "sentinel", registerToken} {
			if strings.Contains(body, private) {
				t.Errorf("%s shows %q", path, private)
			}
		}
	}
	if _, body := getPage(t, base, path, session); !strings.Contains(body, `<a href="`+path+`/reviewers">Reviewers</a>`) {
		t.Errorf("%s: no link to the reviewers", path)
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
		want("/acme/app/pulls/"+id+"/reviewers?q=", http.StatusNotFound)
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

// The front page shows the pull requests that wait for the visitor, with only the
// documented grants.
func TestServeWaiting(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	db, file := newTestDatabase(t)
	if out, err := runDatabase(t, "bootstrap", "-database-dsn-file="+file); err != nil {
		t.Fatal(out)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	const author = "01JT0000000000000000000000"
	subject := []byte("oidc-0123456789abcdef0123456789abcdef:sentinel")
	exec(`INSERT INTO margit_collaboration.profiles (account_id, handle) VALUES ($1, 'zz_visitor')`, testAccount)
	for repositoryID, title := range map[string]string{otherAccount: "Add search", author: "zz_unreadable"} {
		pr, err := pulls.Open(t.Context(), db, pulls.OpenRequest{
			RepositoryID: repositoryID, Opener: pulls.Actor{AccountID: author, Subject: string(subject)}, IdempotencyKey: "open", Title: title,
			SourceRef: "refs/heads/topic", TargetRef: "refs/heads/main",
			SourceOID: strings.Repeat("1", 40), TargetOID: strings.Repeat("2", 40), MergeBaseOID: strings.Repeat("3", 40),
		})
		if err != nil {
			t.Fatal(err)
		}
		exec(`
INSERT INTO margit_collaboration.reviewer_assignments (repository_id, pull_request_id, account_id, assigner_account_id, assigner_subject)
VALUES ($1, $2, $3, $4, $5)`, repositoryID, pr.ID, testAccount, author, subject)
	}

	password, role := rand.Text(), "margit_test_"+strings.ToLower(rand.Text())
	exec("CREATE ROLE " + role + " LOGIN PASSWORD '" + password + "'")
	t.Cleanup(func() {
		for _, query := range []string{"DROP OWNED BY " + role, "DROP ROLE " + role} {
			if _, err := db.ExecContext(context.WithoutCancel(t.Context()), query); err != nil {
				t.Errorf("%s: %v", query, err)
			}
		}
	})
	for _, text := range []string{"profiles TO forge_serve", "reviewer_listings TO forge_serve"} {
		exec(strings.ReplaceAll(documentedSQL(t, text), "forge_serve", role))
	}
	dsn, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(strings.TrimSpace(string(dsn)))
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(role, password)

	p := newIdP(t)
	args := append(flags(authArgs(t, p.URL)), "-storage-url="+commentStorage(t, p).URL, "-database-dsn-file="+writeFile(t, u.String()),
		"-reviewer-secret-file="+writeFile(t, keyText(4)))
	front := func(args []string) string {
		t.Helper()
		base, stop := startForge(t, args)
		status, body := getPage(t, base, "/", wantSignIn(t, p, base, "login-1", "kn@netic.dk"))
		if status != http.StatusOK || !strings.Contains(body, `<a href="/acme/app">app</a>`) && !strings.Contains(body, `<a href="/acme/app">app <`) {
			t.Errorf("status %d without the repository:\n%s", status, body)
		}
		log := stop()
		wantCleanLog(t, log)
		for _, private := range []string{"zz_", "sentinel", author, testAccount} {
			if strings.Contains(body, private) || strings.Contains(log, private) {
				t.Errorf("%q is on the page or in the log", private)
			}
		}
		return body
	}
	if body := front(append(slices.Clone(args), "-browser-pull-requests")); strings.Count(body, "<bdi>Add search</bdi>") != 1 || strings.Contains(body, "can be missing") {
		t.Errorf("no waiting pull request:\n%s", body)
	}
	if body := front(append(args, "-storage-url="+pullStorage(t, p).URL)); strings.Contains(body, "Waiting for you") {
		t.Errorf("without -browser-pull-requests:\n%s", body)
	}
}
