package main

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
)

// TestServeAssignment assigns and removes with the forms of the reviewers page,
// from the second page of each view too, and sends the first form again after a
// restore of the database from before both.
func TestServeAssignment(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	db, file := newTestDatabase(t)
	if out, err := runDatabase(t, "bootstrap", "-database-dsn-file="+file); err != nil {
		t.Fatal(out)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatal(err)
		}
	}
	const subject = "oidc-0123456789abcdef0123456789abcdef:sentinel"
	pr, err := pulls.Open(t.Context(), db, pulls.OpenRequest{
		RepositoryID: otherAccount, Opener: pulls.Actor{AccountID: testAccount, Subject: subject}, IdempotencyKey: "open", Title: "Add search",
		SourceRef: "refs/heads/topic", TargetRef: "refs/heads/main",
		SourceOID: strings.Repeat("1", 40), TargetOID: strings.Repeat("2", 40), MergeBaseOID: strings.Repeat("3", 40),
	})
	if err != nil {
		t.Fatal(err)
	}
	list := func() {
		t.Helper()
		exec(`
INSERT INTO margit_collaboration.reviewer_listings (repository_id, account_id, acting_subject, expires_at)
SELECT $1, account_id, $2, now() + interval '1 hour' FROM margit_collaboration.profiles WHERE handle LIKE 'zz%'`, otherAccount, []byte(subject))
	}
	for i := range 31 {
		exec(`INSERT INTO margit_collaboration.profiles (account_id, handle) VALUES ($1, $2), ($3, $4)`,
			fmt.Sprintf("01JT00000000000000000000%02d", i), fmt.Sprintf("aa%02d", i), fmt.Sprintf("01JV00000000000000000000%02d", i), fmt.Sprintf("zz_person%02d", i))
	}
	list()
	exec(`
INSERT INTO margit_collaboration.reviewer_assignments (repository_id, pull_request_id, account_id, assigner_account_id, assigner_subject)
SELECT $1, $2, account_id, $3, $4 FROM margit_collaboration.profiles WHERE handle LIKE 'aa%'`, otherAccount, pr.ID, testAccount, []byte(subject))

	p := newIdP(t)
	auth := authArgs(t, p.URL)
	extra := []string{
		"-storage-url=" + commentStorage(t, p).URL, "-database-dsn-file=" + file,
		"-reviewer-secret-file=" + writeFile(t, keyText(4)), "-browser-pull-requests",
	}
	base, stop := startForge(t, append(flags(auth), extra...))
	session := wantSignIn(t, p, base, "login-1", "kn@netic.dk")
	path := "/acme/app/pulls/" + pr.ID + "/reviewers"
	hidden := regexp.MustCompile(`<input type="hidden" name="([^"]+)" value="([^"]+)">`)

	open := func(query, handle string) url.Values {
		t.Helper()
		status, body := getPage(t, base, path+query, session)
		_, body, ok := strings.Cut(body, "<li><span>"+handle+"</span>")
		if status != http.StatusOK || !ok {
			t.Fatalf("%s: status %d and no form for %s", query, status, handle)
		}
		body, _, _ = strings.Cut(body, "</form>")
		form := url.Values{}
		for _, m := range hidden.FindAllStringSubmatch(body, -1) {
			form.Set(m[1], m[2])
		}
		return form
	}
	post := func(route string, form url.Values, want int) string {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+path+route, strings.NewReader(form.Encode()))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.AddCookie(&http.Cookie{Name: session.Name, Value: session.Value})
		hc := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != want || want == http.StatusSeeOther && resp.Header.Get("Location") != path {
			t.Fatalf("status %d, Location %q, want %d:\n%s", resp.StatusCode, resp.Header.Get("Location"), want, b)
		}
		return string(b)
	}
	wantAssigned := func(what, handle string, want bool) {
		t.Helper()
		var got bool
		if err := db.QueryRowContext(t.Context(), `
SELECT EXISTS (SELECT FROM margit_collaboration.reviewer_assignments a JOIN margit_collaboration.profiles f USING (account_id)
	WHERE a.repository_id = $1 AND a.pull_request_id = $2 AND f.handle = $3)`, otherAccount, pr.ID, handle).Scan(&got); err != nil || got != want {
			t.Errorf("%s: %s is assigned %v, %v, want %v", what, handle, got, err, want)
		}
	}

	// Each of these is the last of 31 people.
	post("", open("?q=zz&cursor=zz_person29", "zz_person30"), http.StatusSeeOther)
	wantAssigned("second page of a search", "zz_person30", true)
	post("/remove", open("?cursor=aa29", "aa30"), http.StatusSeeOther)
	wantAssigned("second page of the assigned reviewers", "aa30", false)

	// Removing the others leaves room for zz_person07 on the first page.
	exec(`DELETE FROM margit_collaboration.reviewer_assignments`)
	assign := open("?q=zz_person07", "zz_person07")
	other := url.Values{}
	for k, v := range assign {
		other[k] = v
	}
	other.Set("handle", "zz_person08")
	if body := post("", other, http.StatusForbidden); strings.Contains(body, assign.Get("idempotency_key")) {
		t.Errorf("another handle gets the form back:\n%s", body)
	}
	wantAssigned("another handle", "zz_person08", false)

	// A merge refuses each form, and names its own state. While it is pending, the
	// page keeps the key, which works after a cancellation.
	merges := func(route string, form url.Values, assigned bool) {
		t.Helper()
		for state, title := range map[string]string{"merging": "Merge pending", "merged": "Pull request merged"} {
			exec(`UPDATE margit_collaboration.pull_requests SET state = $1`, state)
			body := post(route, form, http.StatusConflict)
			if !strings.Contains(body, title) || strings.Contains(body, form.Get("idempotency_key")) != (state == "merging") {
				t.Errorf("%s%s: want %q, and the form only while the merge is pending:\n%s", state, route, title, body)
			}
			wantAssigned(state+route, "zz_person07", assigned)
		}
		exec(`UPDATE margit_collaboration.pull_requests SET state = 'open'`)
	}
	merges("", assign, false)
	post("", assign, http.StatusSeeOther)
	wantAssigned("assign", "zz_person07", true)
	remove := open("", "zz_person07")
	merges("/remove", remove, true)
	post("/remove", remove, http.StatusSeeOther)
	wantAssigned("remove", "zz_person07", false)
	post("", assign, http.StatusSeeOther)
	wantAssigned("the first form again", "zz_person07", false)

	// The restored database has neither key. The operator deletes the listings, and
	// zz_person07 agrees again.
	restore := func() {
		t.Helper()
		exec(`DELETE FROM margit_collaboration.reviewer_assignments`)
		exec(`DELETE FROM margit_collaboration.idempotency_keys`)
		exec(`DELETE FROM margit_collaboration.reviewer_listings`)
		list()
	}
	restore()

	// With the old CSRF key, the first form would assign the person again.
	post("", assign, http.StatusSeeOther)
	wantAssigned("restored with the old CSRF key", "zz_person07", true)
	restore()
	log := stop()
	wantCleanLog(t, log)

	auth["csrf-key-file"] = writeFile(t, keyText(9))
	base, stop = startForge(t, append(flags(auth), extra...))
	body := post("", assign, http.StatusForbidden)
	wantAssigned("restored with a new CSRF key", "zz_person07", false)

	// The page has a new token and the same retry handle, and doesn't name the
	// person. Sending it is a new decision, which the page must not deny.
	if !strings.Contains(body, "the retry can make the change again") {
		t.Errorf("the page doesn't say that a retry can assign again:\n%s", body)
	}
	_, form, ok := strings.Cut(body, `<form action="`+path+`" method="post">`)
	if !ok || strings.Contains(body, "zz_person07") || !strings.Contains(form, assign.Get("idempotency_key")) || strings.Contains(form, assign.Get("csrf")) {
		t.Fatalf("want a form with a new token and the same retry handle:\n%s", body)
	}
	form, _, _ = strings.Cut(form, "</form>")
	fresh := url.Values{"handle": {"zz_person07"}}
	for _, m := range hidden.FindAllStringSubmatch(form, -1) {
		fresh.Set(m[1], m[2])
	}
	post("", fresh, http.StatusSeeOther)
	wantAssigned("confirmed again", "zz_person07", true)
	post("/remove", remove, http.StatusForbidden)
	wantAssigned("delayed removal", "zz_person07", true)
	log += stop()
	wantCleanLog(t, log)
	if strings.Contains(log, "zz_person") {
		t.Errorf("the log has a handle:\n%s", log)
	}
}
