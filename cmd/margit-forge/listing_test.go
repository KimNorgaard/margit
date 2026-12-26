package main

import (
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"
)

// TestServeListing lists and withdraws with the forms of the page, and sends the
// first form again after a restore of the database from before both, or from
// between them.
func TestServeListing(t *testing.T) {
	t.Run("from before both", func(t *testing.T) { checkListingRestore(t, false) })
	t.Run("from between them", func(t *testing.T) { checkListingRestore(t, true) })
}

// checkListingRestore restores a database that has the key of the first form only if
// keyKept is set.
func checkListingRestore(t *testing.T, keyKept bool) {
	t.Helper()
	t.Setenv("PGSERVICE", "")
	db, file := newTestDatabase(t)
	if out, err := runDatabase(t, "bootstrap", "-database-dsn-file="+file); err != nil {
		t.Fatal(out)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO margit_collaboration.profiles (account_id, handle) VALUES ($1, 'ann')`, testAccount); err != nil {
		t.Fatal(err)
	}
	p := newIdP(t)
	auth := authArgs(t, p.URL)
	extra := []string{
		"-storage-url=" + commentStorage(t, p).URL, "-database-dsn-file=" + file,
		"-reviewer-secret-file=" + writeFile(t, keyText(4)), "-browser-pull-requests",
	}
	base, stop := startForge(t, append(flags(auth), extra...))
	session := wantSignIn(t, p, base, "login-1", "kn@netic.dk")
	const path = "/acme/app/reviewers"
	hidden := regexp.MustCompile(`<input type="hidden" name="([^"]+)" value="([^"]+)">`)

	open := func(class string) url.Values {
		t.Helper()
		status, body := getPage(t, base, path, session)
		_, body, ok := strings.Cut(body, `<form class="`+class+`"`)
		if status != http.StatusOK || !ok {
			t.Fatalf("status %d and no %s form", status, class)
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
	wantListed := func(what string, want int) {
		t.Helper()
		var n int
		if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM margit_collaboration.reviewer_listings WHERE repository_id = $1 AND account_id = $2`,
			otherAccount, testAccount).Scan(&n); err != nil || n != want {
			t.Errorf("%s: %d listings, %v, want %d", what, n, err, want)
		}
	}

	first, withdraw := open("listing"), open("withdraw")
	post("", first, http.StatusSeeOther)
	wantListed("list", 1)
	post("/withdraw", withdraw, http.StatusSeeOther)
	wantListed("withdraw", 0)
	post("", first, http.StatusSeeOther)
	wantListed("the first form again", 0)

	// The operator deletes the listings of a restored database, but not its keys.
	restore := func() {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), `DELETE FROM margit_collaboration.reviewer_listings`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(t.Context(), `DELETE FROM margit_collaboration.idempotency_keys WHERE NOT ($1 AND idempotency_key = $2)`,
			keyKept, first.Get("idempotency_key")); err != nil {
			t.Fatal(err)
		}
		var n, want int
		if keyKept {
			want = 1
		}
		if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM margit_collaboration.idempotency_keys`).Scan(&n); err != nil || n != want {
			t.Fatalf("%d keys after the restore, %v, want %d", n, err, want)
		}
	}
	restore()

	// With the old CSRF key, the first form would list the person again, or report
	// success without a listing if its key is there.
	post("", first, http.StatusSeeOther)
	if keyKept {
		wantListed("restored with the old CSRF key", 0)
	} else {
		wantListed("restored with the old CSRF key", 1)
	}
	restore()
	wantCleanLog(t, stop())

	auth["csrf-key-file"] = writeFile(t, keyText(9))
	base, stop = startForge(t, append(flags(auth), extra...))
	body := post("", first, http.StatusForbidden)
	if strings.Contains(body, first.Get("idempotency_key")) || strings.Contains(body, "<form") || !strings.Contains(body, `<a href="`+path+`">Open the reviewer listing</a>`) {
		t.Errorf("want a link and neither a handle nor a form:\n%s", body)
	}
	wantListed("restored with a new CSRF key", 0)
	post("", open("listing"), http.StatusSeeOther)
	wantListed("a new form", 1)
	wantCleanLog(t, stop())
}
