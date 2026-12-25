package reviewers_test

import (
	"bytes"
	"database/sql"
	"encoding/json/v2"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/internal/forge/reviewers"
	"github.com/KimNorgaard/margit/pkg/client"
)

const (
	selfPath     = "/-/forge/v1/repos/acme/app/reviewers/self"
	staleConsent = "consent value is stale"
)

var selfMethods = []string{http.MethodGet, http.MethodPost, http.MethodDelete}

// selfAPI is one forge pod in front of a fake storage. mgt_bob and mgt_bob2 are
// two logins of bob, who has a profile and can write.
type selfAPI struct {
	*searchStorage
	handler http.Handler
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

// want sends r, checks the status and the headers, and returns the body. No
// body or log may identify a person or hold a credential, an idempotency key or
// text from storage. Only a GET may return a consent value.
func (a *selfAPI) want(r *http.Request, status int) map[string]string {
	a.t.Helper()
	w := httptest.NewRecorder()
	a.handler.ServeHTTP(w, r)
	text := w.Body.String()
	if w.Code != status {
		a.t.Fatalf("%s %s: status %d, want %d: %s", r.Method, r.URL.Path, w.Code, status, text)
	}
	contentType := "application/json"
	var got map[string]string
	if status == http.StatusNoContent {
		contentType = ""
		if text != "" {
			a.t.Errorf("%s: body %q with a 204", r.Method, text)
		}
	} else if err := json.Unmarshal([]byte(text), &got); err != nil || len(got) != 1 {
		a.t.Fatalf("%s: got %q, %v, want one field", r.Method, text, err)
	}
	if status >= 400 && got["message"] == "" {
		a.t.Errorf("%s: error body %s", r.Method, text)
	}
	secrets := []string{alice, bob, issuer, "mgt_", searchSecret, "sentinel", "list-1", "withdraw-1"}
	if consent := r.Header.Get("Margit-Reviewer-Consent"); consent != "" {
		secrets = append(secrets, consent)
	}
	for _, s := range secrets {
		if strings.Contains(text, s) || strings.Contains(a.log.String(), s) {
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
	return got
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
		selfPath + "/", "/-/forge/v1/repos/acme/app/reviewers", "/-/forge/v1/repos/acme//reviewers/self",
		"/-/forge/v1/repos/x/../acme/app/reviewers/self", "/-/forge/v1/repos/acme/%2e%2e/reviewers/self",
	} {
		for _, method := range selfMethods {
			r := httptest.NewRequestWithContext(t.Context(), method, path, nil)
			r.Header.Set("Authorization", "Bearer mgt_bob")
			a.want(r, http.StatusNotFound)
		}
	}
	a.want(a.request(http.MethodPut, "mgt_bob", "list-1", ""), http.StatusNotFound)

	// This name would reach another route of storage.
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/-/forge/v1/repos/acme/app%2Fx/reviewers/self", nil)
	r.Header.Set("Authorization", "Bearer mgt_bob")
	a.want(r, http.StatusNotFound)
	if len(a.batches) != 0 {
		t.Error("storage was asked for write access")
	}
}
