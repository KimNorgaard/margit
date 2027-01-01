package reviewers_test

import (
	"bytes"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/internal/forge/reviewers"
	"github.com/KimNorgaard/margit/pkg/client"
)

const (
	searchPath   = "/-/forge/v1/repos/acme/app/reviewers"
	selfPath     = searchPath + "/self"
	staleConsent = "consent value is stale"
)

var selfMethods = []string{http.MethodGet, http.MethodPost, http.MethodDelete}

// selfAPI is one forge pod in front of a fake storage. mgt_bob and mgt_bob2 are
// two logins of bob, who has a profile and can write.
type selfAPI struct {
	*searchStorage
	handler http.Handler
	key     [32]byte // the CSRF key
	log     bytes.Buffer
}

func newSelfAPI(t *testing.T, db *sql.DB) *selfAPI {
	t.Helper()
	a := &selfAPI{searchStorage: newSearchStorage(t, db)}
	for tok, subject := range map[string]string{"mgt_bob": "bob\x00\\000", "mgt_bob2": "second"} {
		a.callers[tok] = map[string]any{"kind": "human", "subject": issuer + subject, "account_id": bob}
		a.writers[tok] = true
	}
	a.useKey(csrfKey)
	return a
}

// useKey replaces the pod with one that has another CSRF key.
func (a *selfAPI) useKey(key [32]byte) {
	a.key = key
	a.handler = reviewers.NewHandler(a.db, a.client, searchSecret, key, slog.New(slog.NewJSONHandler(&a.log, nil)))
}

func (a *selfAPI) request(method, tok, key, consent string) *http.Request {
	r := httptest.NewRequestWithContext(a.t.Context(), method, selfPath, nil)
	r.Header.Set("Authorization", "Bearer "+tok)
	if method != http.MethodGet {
		r.Header.Set("Idempotency-Key", key)
		r.Header.Set("Margit-Reviewer-Consent", consent)
	}
	return r
}

// want is send for a response with one text field, or none for a 204.
func (a *selfAPI) want(r *http.Request, status int) map[string]string {
	a.t.Helper()
	text, _ := a.send(r, status)
	if status == http.StatusNoContent {
		return nil
	}
	var got map[string]string
	if err := json.Unmarshal([]byte(text), &got); err != nil || len(got) != 1 {
		a.t.Fatalf("%s: got %q, %v, want one field", r.Method, text, err)
	}
	if status >= 400 && got["message"] == "" {
		a.t.Errorf("%s: error body %s", r.Method, text)
	}
	return got
}

// send sends r, checks the status and the headers, and returns the body and
// Link. No body, Link or log may identify a person by more than a handle or
// hold a credential, an idempotency key or text from storage. Only a GET may
// return a consent value, and only a 200 has a Link.
func (a *selfAPI) send(r *http.Request, status int) (text, link string) {
	a.t.Helper()
	w := httptest.NewRecorder()
	a.handler.ServeHTTP(w, r)
	text, link = w.Body.String(), w.Header().Get("Link")
	if w.Code != status {
		a.t.Fatalf("%s %s: status %d, want %d: %s", r.Method, r.URL.Path, w.Code, status, text)
	}
	contentType := "application/json"
	if status == http.StatusNoContent {
		contentType = ""
		if text != "" {
			a.t.Errorf("%s: body %q with a 204", r.Method, text)
		}
	}
	if status != http.StatusOK && link != "" {
		a.t.Errorf("%s: status %d with the Link %q", r.Method, status, link)
	}
	secrets := []string{alice, bob, issuer, "mgt_", searchSecret, "sentinel", "list-1", "withdraw-1"}
	for _, name := range []string{"Margit-Reviewer-Consent", "Margit-Write-Intent"} {
		if value := r.Header.Get(name); value != "" {
			secrets = append(secrets, value)
		}
	}
	for _, s := range secrets {
		if strings.Contains(text+link, s) || strings.Contains(a.log.String(), s) {
			a.t.Errorf("%s: %q in the body %s or the log %s", r.Method, s, text, a.log.String())
		}
	}
	for name, v := range map[string]string{
		"Content-Type": contentType, "Cache-Control": "no-store", "X-Content-Type-Options": "nosniff",
		"Content-Security-Policy": "sandbox", "Location": "", "Access-Control-Allow-Origin": "", "Set-Cookie": "",
	} {
		if w.Header().Get(name) != v {
			a.t.Errorf("%s: %s is %q, want %q", r.Method, name, w.Header().Get(name), v)
		}
	}
	retry := status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable
	if (w.Header().Get("Retry-After") != "") != retry || (w.Header().Get("WWW-Authenticate") != "") != (status == http.StatusUnauthorized) {
		a.t.Errorf("%s: status %d with headers %v", r.Method, status, w.Header())
	}
	return text, link
}

func (a *selfAPI) consent(tok string) string {
	a.t.Helper()
	return a.want(a.request(http.MethodGet, tok, "", ""), http.StatusOK)["consent"]
}

// wantConflict checks the text that tells one 409 from another.
func (a *selfAPI) wantConflict(r *http.Request, message string) {
	a.t.Helper()
	if got := a.want(r, http.StatusConflict)["message"]; got != message {
		a.t.Errorf("%s: message %q, want %q", r.Method, got, message)
	}
}

func TestHandlerSelf(t *testing.T) {
	db, _ := newDatabase(t)
	a := newSelfAPI(t, db)
	const post, del = http.MethodPost, http.MethodDelete

	consent := a.consent("mgt_bob")
	if want := reviewers.ConsentValue(csrfKey, bob, repo); consent != want {
		t.Fatalf("consent %q, want %q", consent, want)
	}
	wantCounts(t, db, "after a GET", 0, 0)

	first := a.want(a.request(post, "mgt_bob", "list-1", consent), http.StatusOK)["expires_at"]
	expires, err := time.Parse(time.RFC3339Nano, first)
	if err != nil || !strings.HasSuffix(first, "Z") {
		t.Fatalf("expires_at %q, %v", first, err)
	}
	wantListing(t, db, repo, issuer+"bob\x00\\000", expires)
	if a.consent("mgt_bob") != consent {
		t.Error("the consent value shows that bob is listed")
	}

	// Another login finishes the retry, and the listing keeps the first subject.
	if got := a.want(a.request(post, "mgt_bob2", "list-1", consent), http.StatusOK)["expires_at"]; got != first {
		t.Errorf("retry: expires_at %q, want %q", got, first)
	}
	wantListing(t, db, repo, issuer+"bob\x00\\000", expires)

	const reused = "the Idempotency-Key was used for another request"
	a.wantConflict(a.request(del, "mgt_bob", "list-1", consent), reused)
	wantCounts(t, db, "conflict", 1, 1)

	a.want(a.request(del, "mgt_bob", "withdraw-1", consent), http.StatusNoContent)
	wantCounts(t, db, "withdrawn", 0, 2)
	a.want(a.request(post, "mgt_bob", "list-1", consent), http.StatusOK)
	wantCounts(t, db, "late retry of the POST", 0, 2)
	a.want(a.request(post, "mgt_bob", "list-2", consent), http.StatusOK)
	a.want(a.request(del, "mgt_bob", "withdraw-1", consent), http.StatusNoContent)
	wantCounts(t, db, "late retry of the DELETE", 1, 3)

	// A pull request has the key already.
	if _, err := pulls.Open(t.Context(), db, openRequest(bob, "pull-1")); err != nil {
		t.Fatal(err)
	}
	a.wantConflict(a.request(post, "mgt_bob", "pull-1", consent), reused)

	// alice has no profile.
	a.want(a.request(post, "mgt_alice", "list-1", a.consent("mgt_alice")), http.StatusUnprocessableEntity)
	wantCounts(t, db, "no profile", 1, 4)
}

// The consent value is compared before the key is looked up, so a stale one is
// refused even if the key is recorded.
func TestHandlerSelfConsent(t *testing.T) {
	db, _ := newDatabase(t)
	a := newSelfAPI(t, db)
	const post, del = http.MethodPost, http.MethodDelete
	consent := a.consent("mgt_bob")
	a.want(a.request(post, "mgt_bob", "list-1", consent), http.StatusOK)

	for _, method := range []string{post, del} {
		for name, value := range map[string]string{
			"other account":    reviewers.ConsentValue(csrfKey, alice, repo),
			"other repository": reviewers.ConsentValue(csrfKey, bob, otherRepo),
			"other key":        reviewers.ConsentValue(newKey, bob, repo),
			"write intent":     pulls.WriteIntent(csrfKey, bob, repo),
		} {
			t.Run(method+" "+name, func(t *testing.T) {
				a.wantConflict(a.request(method, "mgt_bob", "list-1", value), staleConsent)
				a.wantConflict(a.request(method, "mgt_bob", "new", value), staleConsent)
			})
		}
		for name, values := range map[string][]string{
			"none": nil, "empty": {""}, "two": {consent, consent}, "short": {consent[1:]}, "padded": {consent[:62] + "=="},
		} {
			t.Run(method+" "+name, func(t *testing.T) {
				r := a.request(method, "mgt_bob", "list-1", "")
				r.Header["Margit-Reviewer-Consent"] = values
				a.want(r, http.StatusBadRequest)
			})
		}

		// Someone without write access doesn't learn whether a value is stale.
		a.want(a.request(method, "mgt_reader", "new", "x"), http.StatusForbidden)
	}
	wantCounts(t, db, "refused", 1, 1)

	a.useKey(newKey)
	a.wantConflict(a.request(post, "mgt_bob", "list-1", consent), staleConsent)
	a.wantConflict(a.request(del, "mgt_bob", "withdraw-1", consent), staleConsent)
	wantCounts(t, db, "after a new CSRF key", 1, 1)
	a.want(a.request(del, "mgt_bob", "withdraw-2", a.consent("mgt_bob")), http.StatusNoContent)
	wantCounts(t, db, "withdrawn with a new value", 0, 2)
}

// Requests from before a restore arrive after it. The first one lists bob, and
// the second withdraws.
func TestListingAfterRestore(t *testing.T) {
	for name, tt := range map[string]struct {
		restored bool
		recorded int // how many of the two requests the database holds afterwards
	}{
		"database from before the listing":    {true, 0},
		"database from before the withdrawal": {true, 1},
		"database from after the withdrawal":  {true, 2},

		// The database stays, and neither request reached the forge before.
		"bucket or manifest": {false, 0},
	} {
		t.Run(name, func(t *testing.T) {
			db, cfg := newDatabase(t)
			a := newSelfAPI(t, db)
			consent := a.consent("mgt_bob")
			list := func() *http.Request { return a.request(http.MethodPost, "mgt_bob", "list-1", consent) }
			withdraw := func() *http.Request { return a.request(http.MethodDelete, "mgt_bob", "withdraw-1", consent) }
			use := func(db *sql.DB, key [32]byte) {
				a.db = db
				a.useKey(key)
			}
			if tt.restored {
				deliver := []func(){
					func() { a.want(list(), http.StatusOK) },
					func() { a.want(withdraw(), http.StatusNoContent) },
				}
				for _, send := range deliver[:tt.recorded] {
					send()
				}
				_ = db.Close()
				backup := backUp(t, cfg)
				use(connect(t, cfg), csrfKey)
				for _, send := range deliver[tt.recorded:] {
					send()
				}
				wantCounts(t, a.db, "before the restore", 0, 2)
				_ = a.db.Close()
				db = connect(t, backup)
			}

			// The operator deletes the listings and replaces the CSRF key.
			exec(t, db, `DELETE FROM margit_collaboration.reviewer_listings`)
			use(db, newKey)
			for range 2 {
				a.wantConflict(list(), staleConsent)
			}
			wantCounts(t, db, "delayed listing", 0, tt.recorded)

			again := a.want(a.request(http.MethodPost, "mgt_bob", "again", a.consent("mgt_bob")), http.StatusOK)["expires_at"]
			expires, err := time.Parse(time.RFC3339Nano, again)
			if err != nil {
				t.Fatal(err)
			}
			for range 2 {
				a.wantConflict(withdraw(), staleConsent)
			}
			wantListing(t, db, repo, issuer+"bob\x00\\000", expires)
			wantCounts(t, db, "delayed withdrawal", 1, tt.recorded+1)

			// The old CSRF key lets through what the database has no key for, so the
			// restore needs a new one.
			use(db, csrfKey)
			left, listed := 0, 1
			if tt.recorded == 2 {
				left = 1
			}
			if tt.recorded >= 1 {
				listed = 0
			}
			a.want(withdraw(), http.StatusNoContent)
			if got := count(t, db, "reviewer_listings"); got != left {
				t.Errorf("withdrawal with the old key: %d listings, want %d", got, left)
			}
			exec(t, db, `DELETE FROM margit_collaboration.reviewer_listings`)
			a.want(list(), http.StatusOK)
			if got := count(t, db, "reviewer_listings"); got != listed {
				t.Errorf("listing with the old key: %d listings, want %d", got, listed)
			}
		})
	}
}

// The repository is deleted and another one gets its name. A replay changes
// nothing in either, also with values for the new one.
func TestReplayAfterReplacement(t *testing.T) {
	db, _ := newDatabase(t)
	a := newSelfAPI(t, db)
	pr := newAssignable(t, db)
	list := a.request(http.MethodPost, "mgt_bob", "list-1", a.consent("mgt_bob"))
	a.want(list, http.StatusOK)
	assign := func() *http.Request { return a.assign("mgt_alice", pr.ID, "assign", "bob") }
	remove := func() *http.Request { return a.remove("mgt_alice", pr.ID, "remove", "bob") }
	a.wantAssigned(assign(), http.StatusCreated)
	listings, keys := count(t, db, "reviewer_listings"), count(t, db, "idempotency_keys")

	a.repos["app"] = otherRepo
	a.wantConflict(list, staleConsent)
	a.wantConflict(assign(), staleIntent)
	a.wantConflict(remove(), staleIntent)
	for _, r := range []*http.Request{assign(), remove()} {
		r.Header.Set("Margit-Write-Intent", pulls.WriteIntent(csrfKey, alice, otherRepo))
		a.want(r, http.StatusNotFound)
	}
	wantCounts(t, db, "replayed", listings, keys)
	wantAssignmentCounts(t, db, "replayed", 1, 1)
}

func TestHandlerSelfAccess(t *testing.T) {
	db, _ := newDatabase(t)
	a := newSelfAPI(t, db)
	consent := a.consent("mgt_bob")
	a.want(a.request(http.MethodPost, "mgt_bob", "list-1", consent), http.StatusOK)

	for _, method := range selfMethods {
		send := func(tok string, status int) {
			t.Helper()
			a.want(a.request(method, tok, "list-1", consent), status)
		}
		send("mgt_unknown", http.StatusUnauthorized)
		for _, tok := range []string{"mgt_reader", "mgt_unbound", "mgt_ci"} {
			send(tok, http.StatusForbidden)
		}

		// A retry makes the same checks, although the key is recorded.
		a.writers["mgt_bob"] = false
		send("mgt_bob", http.StatusForbidden)
		a.writers["mgt_bob"] = true

		// The name leads to another repository between two of the checks.
		a.onActive = func([]string) { a.repos["app"] = otherRepo }
		send("mgt_bob", http.StatusServiceUnavailable)
		a.onActive, a.repos["app"] = nil, repo

		for name, change := range map[string]func(*http.Request){
			"none":        func(r *http.Request) { r.Header.Del("Authorization") },
			"cookie only": func(r *http.Request) { r.Header.Del("Authorization"); r.Header.Set("Cookie", "session=mgt_bob") },
			"Basic":       func(r *http.Request) { r.SetBasicAuth("x", "mgt_bob") },
			"two":         func(r *http.Request) { r.Header.Add("Authorization", "Bearer mgt_bob") },
		} {
			t.Run(method+" "+name, func(t *testing.T) {
				before := len(a.batches)
				r := a.request(method, "mgt_bob", "list-1", consent)
				change(r)
				a.want(r, http.StatusUnauthorized)
				if len(a.batches) != before {
					t.Error("storage was called")
				}
			})
		}
	}
	wantCounts(t, db, "refused", 1, 1)
}

func TestHandlerSelfInput(t *testing.T) {
	const jsonType = "application/json"
	a := newSelfAPI(t, nil)
	for name, tt := range map[string]struct {
		keys              []string
		contentType, body string
		status            int
	}{
		"no key":      {nil, "", "", http.StatusBadRequest},
		"two keys":    {[]string{"a", "b"}, "", "", http.StatusBadRequest},
		"empty key":   {[]string{""}, "", "", http.StatusUnprocessableEntity},
		"long key":    {[]string{strings.Repeat("k", 256)}, "", "", http.StatusUnprocessableEntity},
		"form":        {[]string{"a"}, "application/x-www-form-urlencoded", "a=b", http.StatusUnsupportedMediaType},
		"field":       {[]string{"a"}, jsonType, `{"account_id":"x"}`, http.StatusBadRequest},
		"null":        {[]string{"a"}, jsonType, "null", http.StatusBadRequest},
		"two objects": {[]string{"a"}, jsonType, "{}{}", http.StatusBadRequest},
		"large body":  {[]string{"a"}, jsonType, "{}" + strings.Repeat(" ", 16<<10), http.StatusRequestEntityTooLarge},

		// mgt_reader can't write, so these requests got past the checks of the input.
		"object":         {[]string{"a"}, jsonType, " {}", http.StatusForbidden},
		"unknown length": {[]string{"a"}, "", "", http.StatusForbidden},
	} {
		t.Run(name, func(t *testing.T) {
			for _, method := range []string{http.MethodPost, http.MethodDelete} {
				before := len(a.batches)
				r := a.request(method, "mgt_reader", "", "")
				r.Header["Idempotency-Key"] = tt.keys
				r.Header.Set("Content-Type", tt.contentType)
				r.Body, r.ContentLength = io.NopCloser(strings.NewReader(tt.body)), -1
				a.want(r, tt.status)
				if called := len(a.batches) != before; called != (tt.status == http.StatusForbidden) {
					t.Errorf("%s: storage called is %t", method, called)
				}
			}
		})
	}
}

func TestHandlerSelfFails(t *testing.T) {
	const busy, down = http.StatusTooManyRequests, http.StatusServiceUnavailable
	db, _ := newDatabase(t)
	a := newSelfAPI(t, db)
	consent := a.consent("mgt_bob")
	for _, tt := range []struct {
		step   string
		answer http.HandlerFunc
		status int
	}{
		{"caller", searchRefuse(http.StatusNotFound, ""), down},
		{"caller", searchRefuse(http.StatusInternalServerError, ""), down},
		{"repo", searchRefuse(http.StatusNotFound, ""), http.StatusNotFound},
		{"repo", searchRefuse(http.StatusInternalServerError, ""), down},
		{"active", searchRefuse(http.StatusNotFound, ""), down},
		{"active", searchRefuse(busy, ""), busy},
		{"active", searchRefuse(http.StatusForbidden, client.CodeInvalidReviewerClient), down},
	} {
		a.answers = map[string]http.HandlerFunc{tt.step: tt.answer}
		for _, method := range selfMethods {
			a.want(a.request(method, "mgt_bob", "list-1", consent), tt.status)
		}
	}
	a.answers = nil
	wantCounts(t, db, "storage failed", 0, 0)

	// A GET needs no database.
	_ = db.Close()
	a.log.Reset()
	a.consent("mgt_bob")
	for _, method := range []string{http.MethodPost, http.MethodDelete} {
		a.want(a.request(method, "mgt_bob", "list-1", consent), down)
		if route := `"route":"` + method + ` /-/forge/v1/repos/{org}/{repo}/reviewers/self"`; !strings.Contains(a.log.String(), route) {
			t.Errorf("no %s in the log %s", route, a.log.String())
		}
	}
}

func TestHandlerSelfPaths(t *testing.T) {
	a := newSelfAPI(t, nil)
	for _, path := range []string{
		selfPath + "/", searchPath + "/", "/-/forge/v1/repos/acme//reviewers/self",
		"/-/forge/v1/repos/x/../acme/app/reviewers/self", "/-/forge/v1/repos/acme/%2e%2e/reviewers/self",
	} {
		for _, method := range selfMethods {
			r := httptest.NewRequestWithContext(t.Context(), method, path, nil)
			r.Header.Set("Authorization", "Bearer mgt_bob")
			a.want(r, http.StatusNotFound)
		}
	}
	a.want(a.request(http.MethodPut, "mgt_bob", "list-1", ""), http.StatusNotFound)
	for _, method := range []string{http.MethodPost, http.MethodDelete} {
		r := a.request(method, "mgt_bob", "list-1", "")
		r.URL.Path = searchPath
		a.want(r, http.StatusNotFound)
	}

	// This name would reach another route of storage.
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/-/forge/v1/repos/acme/app%2Fx/reviewers/self", nil)
	r.Header.Set("Authorization", "Bearer mgt_bob")
	a.want(r, http.StatusNotFound)
	if len(a.batches) != 0 {
		t.Error("storage was asked for write access")
	}
}

func (a *selfAPI) search(tok, query string) *http.Request { return a.get(tok, searchPath, query) }

func (a *selfAPI) get(tok, path, query string) *http.Request {
	r := httptest.NewRequestWithContext(a.t.Context(), http.MethodGet, path+"?"+query, nil)
	r.Header.Set("Authorization", "Bearer "+tok)
	return r
}

func (a *selfAPI) wantReviewers(query, next string, handles ...string) {
	a.t.Helper()
	a.wantHandles(searchPath, query, next, handles...)
}

// wantHandles checks the exact body, so that nothing but handles is in it, and
// the exact query in Link, which is "" on the last page.
func (a *selfAPI) wantHandles(path, query, next string, handles ...string) {
	a.t.Helper()
	text, link := a.send(a.get("mgt_bob", path, query), http.StatusOK)
	body := `{"reviewers":[`
	for i, handle := range handles {
		if i > 0 {
			body += ","
		}
		body += `{"handle":"` + handle + `"}`
	}
	if body += "]}"; text != body {
		a.t.Errorf("%q: got %s, want %s", query, text, body)
	}
	if next != "" {
		next = "<" + path + "?" + next + `>; rel="next"`
	}
	if link != next {
		a.t.Errorf("%q: Link %q, want %q", query, link, next)
	}
}

func TestHandlerSearch(t *testing.T) {
	db, _ := newDatabase(t)
	a := newSelfAPI(t, db)
	a.wantReviewers("", "")
	for i, handle := range []string{"p_0", "p_1", "p_2", "p_3", "p_4", "p_5", "px"} {
		addPerson(t, db, i, repo, handle)
	}
	addPerson(t, db, 7, otherRepo, "p_elsewhere")
	a.suspended[person(1)], a.suspended[person(5)] = true, true

	a.wantReviewers("", "", "p_0", "p_2", "p_3", "p_4", "px")
	a.wantReviewers("q=", "", "p_0", "p_2", "p_3", "p_4", "px")
	a.wantReviewers("q=nobody", "")

	// The next page keeps the prefix and the limit. Suspended people inside a
	// page and after the last one leave no trace.
	a.wantReviewers("q=p_&limit=2", "cursor=p_2&limit=2&q=p_", "p_0", "p_2")
	a.wantReviewers("cursor=p_2&limit=2&q=p_", "", "p_3", "p_4")

	// Unknown parameters are ignored, even if repeated, and aren't in Link.
	a.wantReviewers("extra=a&extra=b&q=p_&limit=2", "cursor=p_2&limit=2&q=p_", "p_0", "p_2")

	// The cursor still works once its person is suspended.
	a.suspended[person(2)] = true
	a.wantReviewers("cursor=p_2&limit=1&q=p_", "cursor=p_3&limit=1&q=p_", "p_3")

	// The expired rows are still there.
	age(t, db)
	a.wantReviewers("", "")
	wantCounts(t, db, "expired", 8, 8)
}

func TestHandlerSearchLimit(t *testing.T) {
	db, _ := newDatabase(t)
	a := newSelfAPI(t, db)
	handles := make([]string, 0, 31)
	for i := range 31 {
		handles = append(handles, fmt.Sprintf("p%02d", i))
		addPerson(t, db, i, repo, handles[i])
	}
	a.wantReviewers("", "cursor=p29&limit=30&q=", handles[:30]...)
	a.wantReviewers("cursor=p29&limit=30&q=", "", handles[30])
}

func TestHandlerSearchRefused(t *testing.T) {
	db, _ := newDatabase(t)
	a := newSelfAPI(t, db)
	addPerson(t, db, 0, repo, "zz_private")
	const query = "q=zz_private&cursor=zz_p"
	want := func(tok string, status int) {
		t.Helper()
		text, _ := a.send(a.search(tok, query), status)
		if strings.Contains(text+a.log.String(), "zz_") {
			t.Errorf("status %d: the search is in the body %s or the log %s", status, text, a.log.String())
		}
	}

	// The repository is public, so mgt_reader can read it.
	want("mgt_unknown", http.StatusUnauthorized)
	for _, tok := range []string{"mgt_reader", "mgt_unbound", "mgt_ci"} {
		want(tok, http.StatusForbidden)
	}
	for name, change := range map[string]func(*http.Request){
		"none":        func(r *http.Request) { r.Header.Del("Authorization") },
		"cookie only": func(r *http.Request) { r.Header.Del("Authorization"); r.Header.Set("Cookie", "session=mgt_bob") },
		"two":         func(r *http.Request) { r.Header.Add("Authorization", "Bearer mgt_bob") },
	} {
		before := len(a.batches)
		r := a.search("mgt_bob", query)
		change(r)
		a.want(r, http.StatusUnauthorized)
		if len(a.batches) != before {
			t.Errorf("%s: storage was called", name)
		}
	}

	// Write access ends, or the name leads to another repository, after the match
	// was read.
	a.batches = nil
	a.onActive = func([]string) { a.writers["mgt_bob"] = len(a.batches) < 2 }
	want("mgt_bob", http.StatusForbidden)
	a.writers["mgt_bob"], a.batches = true, nil
	a.onActive = func([]string) {
		if len(a.batches) == 2 {
			a.repos["app"] = otherRepo
		}
	}
	want("mgt_bob", http.StatusServiceUnavailable)
	a.onActive, a.repos["app"] = nil, repo

	for _, tt := range []struct {
		step   string
		answer http.HandlerFunc
		status int
	}{
		{"caller", searchRefuse(http.StatusNotFound, ""), http.StatusServiceUnavailable},
		{"repo", searchRefuse(http.StatusNotFound, ""), http.StatusNotFound},
		{"active", searchRefuse(http.StatusNotFound, ""), http.StatusServiceUnavailable},
		{"active", searchRefuse(http.StatusTooManyRequests, ""), http.StatusTooManyRequests},
		{"active", searchRefuse(http.StatusForbidden, client.CodeInvalidReviewerClient), http.StatusServiceUnavailable},
	} {
		a.answers = map[string]http.HandlerFunc{tt.step: tt.answer}
		want("mgt_bob", tt.status)
	}
	a.answers = nil

	_ = db.Close()
	a.log.Reset()
	want("mgt_reader", http.StatusForbidden)
	want("mgt_bob", http.StatusServiceUnavailable)
	if route := `"route":"GET /-/forge/v1/repos/{org}/{repo}/reviewers"`; !strings.Contains(a.log.String(), route) {
		t.Errorf("no %s in the log %s", route, a.log.String())
	}
}

func TestHandlerSearchInput(t *testing.T) {
	a := newSelfAPI(t, nil)
	for query, status := range map[string]int{
		"q=%zz":     http.StatusBadRequest,
		"q=a;b":     http.StatusBadRequest,
		"q=a&q=b":   http.StatusUnprocessableEntity,
		"q=a&q=a":   http.StatusUnprocessableEntity,
		"q=Ann":     http.StatusUnprocessableEntity,
		"q=a%25":    http.StatusUnprocessableEntity,
		"q=a%00":    http.StatusUnprocessableEntity,
		"cursor=A":  http.StatusUnprocessableEntity,
		"limit=":    http.StatusUnprocessableEntity,
		"limit=0":   http.StatusUnprocessableEntity,
		"limit=101": http.StatusUnprocessableEntity,
		"limit=x":   http.StatusUnprocessableEntity,

		"cursor=a&cursor=b":            http.StatusUnprocessableEntity,
		"limit=1&limit=1":              http.StatusUnprocessableEntity,
		"extra=a&extra=%zz":            http.StatusBadRequest,
		"extra=a&extra=b&q=a&q=b":      http.StatusUnprocessableEntity,
		"q=" + strings.Repeat("a", 65): http.StatusUnprocessableEntity,
	} {
		a.want(a.search("mgt_bob", query), status)
	}
	if len(a.batches) != 0 || a.log.Len() != 0 {
		t.Errorf("%d requests reached storage, log %s", len(a.batches), a.log.String())
	}
}

func TestHandlerProjection(t *testing.T) {
	db, _ := newDatabase(t)
	if err := collabdb.BootstrapProjection(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	exec(t, db, `SELECT margit_projection.operate('enroll',$1,NULL,NULL,'01JF0000000000000000000002',false)`, repo)
	a := newSelfAPI(t, db)
	a.want(a.search("mgt_bob", "q=zz"), http.StatusServiceUnavailable)
	if !strings.Contains(a.log.String(), collabdb.ErrUnavailable.Error()) {
		t.Errorf("missing reason in log: %s", a.log.String())
	}
	consent := a.consent("mgt_bob")
	a.want(a.request(http.MethodPost, "mgt_bob", "list-1", consent), http.StatusServiceUnavailable)
	wantCounts(t, db, "blocked", 0, 0)
}

func TestProjectionAssignments(t *testing.T) {
	db, _ := newDatabase(t)
	pr := newAssigned(t, db)
	a := newSelfAPI(t, db)
	if err := collabdb.BootstrapProjection(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	exec(t, db, `SELECT margit_projection.operate('enroll',$1,NULL,NULL,'01JF0000000000000000000002',false)`, repo)
	a.want(a.get("mgt_bob", assignedPath("app", pr.ID), ""), http.StatusServiceUnavailable)
	if _, _, err := reviewers.StartAssignment(t.Context(), db, assignBob(pr.ID, "assign")); !errors.Is(err, collabdb.ErrUnavailable) {
		t.Errorf("assign: %v", err)
	}
	wantRemove(t, db, "blocked", removeBob(pr.ID, "remove"), collabdb.ErrUnavailable)
	var count int
	if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM margit_collaboration.reviewer_assignments").Scan(&count); err != nil || count != 1 {
		t.Fatalf("assignments: %d, %v", count, err)
	}
}
