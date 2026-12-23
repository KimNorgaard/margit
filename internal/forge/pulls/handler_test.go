package pulls_test

import (
	"bytes"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/pkg/client"
)

const (
	pullsPath = "/-/forge/v1/repos/acme/app/pulls"
	openBody  = `{"title":"Add search","source_ref":"refs/heads/topic","target_ref":"refs/heads/main"}`
)

var secret = strings.Repeat("s", 43)

// fakeStorage answers the four Storage API routes that the handler uses. Every
// caller it knows can read every repository. A test changes its fields only
// between requests, and in afterCompare.
type fakeStorage struct {
	t  *testing.T
	mu sync.Mutex

	callers  map[string]map[string]any // by token
	writers  map[string]bool           // by token
	repos    map[string]string         // IDs by name
	branches map[string]string         // OIDs by full ref

	// answers replace the answer to a step: caller, repo, active or compare.
	answers      map[string]http.HandlerFunc
	afterCompare func()
	calls        map[string]int
}

func newStorage(t *testing.T) (*fakeStorage, *client.Client) {
	t.Helper()
	human := func(sub, account string) map[string]any {
		return map[string]any{"kind": "human", "subject": issuer + sub, "account_id": account}
	}
	f := &fakeStorage{
		t: t,
		callers: map[string]map[string]any{
			"mgt_alice":     human("alice", alice),
			"mgt_alice-cli": human("alice-cli", alice),
			"mgt_bob":       human("bob", bob),
			"mgt_unbound":   {"kind": "human", "subject": issuer + "new", "account_id": nil},
			"mgt_ci":        {"kind": "service", "subject": "serviceaccount:ci", "account_id": nil},
			"mgt_robot":     {"kind": "robot", "subject": "robot:1", "account_id": alice},
		},
		writers:  map[string]bool{"mgt_alice": true, "mgt_alice-cli": true, "mgt_unbound": true, "mgt_ci": true, "mgt_robot": true},
		repos:    map[string]string{"app": repo, "other": otherRepo},
		branches: map[string]string{"refs/heads/topic": strings.Repeat("1", 40), "refs/heads/main": strings.Repeat("2", 40)},
		answers:  map[string]http.HandlerFunc{},
		calls:    map[string]int{},
	}
	srv := httptest.NewTLSServer(f)
	t.Cleanup(srv.Close)
	return f, client.New(srv.URL, nil, srv.Client())
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.MarshalWrite(w, v)
}

// refuse answers with an error of the Storage API that quotes the credentials.
func refuse(status int, code string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		e := map[string]string{"message": "sentinel " + r.Header.Get("Authorization") + secret, "request_id": repo}
		if code != "" {
			e["code"] = code
		}
		reply(w, status, e)
	}
}

func (f *fakeStorage) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	name, route, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/-/api/v1/repos/acme/"), "/")
	step := map[string]string{"": "repo", "active-accounts": "active", "compare": "compare"}[route]
	if r.URL.Path == "/-/api/v1/caller" {
		step = "caller"
	}
	f.calls[step]++

	if len(r.Header.Values("Cookie")) != 0 {
		f.t.Errorf("%s got a cookie", r.URL.Path)
	}
	want := ""
	if step == "active" {
		want = secret

		// A list that is null or absent leaves AccountIDs nil, and [] doesn't.
		var in struct {
			AccountIDs []string `json:"account_ids"`
		}
		if err := json.UnmarshalRead(r.Body, &in); err != nil || in.AccountIDs == nil || len(in.AccountIDs) != 0 {
			f.t.Errorf("%s got account_ids %#v, %v, want an empty list", r.URL.Path, in.AccountIDs, err)
		}
	}
	if got := r.Header.Get("Margit-Reviewer-Client"); got != want {
		f.t.Errorf("%s got the reviewer secret %q, want %q", r.URL.Path, got, want)
	}

	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	id := f.repos[name]
	switch answer := f.answers[step]; {
	case answer != nil:
		answer(w, r)
	case f.callers[tok] == nil:
		refuse(http.StatusUnauthorized, "")(w, r)
	case step == "caller":
		reply(w, http.StatusOK, f.callers[tok])
	case id == "":
		refuse(http.StatusNotFound, "")(w, r)
	case step == "repo":
		reply(w, http.StatusOK, map[string]string{"id": id, "org": "acme", "name": name, "visibility": "public", "default_branch": "refs/heads/main"})
	case step == "active" && !f.writers[tok]:
		refuse(http.StatusForbidden, "")(w, r)
	case step == "active":
		reply(w, http.StatusOK, map[string]any{"repository_id": id, "account_ids": []string{}})
	default:
		q := r.URL.Query()
		base, head := f.branches[q.Get("base")], f.branches[q.Get("head")]
		if base == "" || head == "" {
			refuse(http.StatusNotFound, "")(w, r)
			return
		}
		reply(w, http.StatusOK, map[string]any{
			"base_oid": base, "head_oid": head, "merge_base": strings.Repeat("3", 40),
			"ahead_by": 1, "behind_by": 1, "commits": []any{}, "files": []any{}, "truncated": false,
		})
		if f.afterCompare != nil {
			f.afterCompare()
		}
	}
}

// api is a handler with its fake storage and its log.
type api struct {
	*fakeStorage
	handler http.Handler
	log     bytes.Buffer
}

// newAPI checks after the test that the log names no person or organization and
// holds no credential or text from storage.
func newAPI(t *testing.T, db *sql.DB) *api {
	t.Helper()
	f, c := newStorage(t)
	a := &api{fakeStorage: f}
	a.handler = pulls.NewHandler(db, c, secret, slog.New(slog.NewJSONHandler(&a.log, nil)))
	t.Cleanup(func() {
		for _, s := range []string{alice, bob, issuer, "acme", "mgt_", secret, "sentinel"} {
			if strings.Contains(a.log.String(), s) {
				t.Errorf("%q in the log:\n%s", s, a.log.String())
			}
		}
	})
	return a
}

// request returns a valid request as tok, which is a POST if body isn't "".
func (a *api) request(tok, path, body string) *http.Request {
	method := http.MethodGet
	if body != "" {
		method = http.MethodPost
	}
	r := httptest.NewRequestWithContext(a.t.Context(), method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+tok)
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Idempotency-Key", "key-1")
	}
	return r
}

// want sends r, checks the status and the headers, and returns the body. An
// error body has only a message, and no body identifies a person.
func (a *api) want(r *http.Request, status int) map[string]any {
	a.t.Helper()
	w := httptest.NewRecorder()
	a.handler.ServeHTTP(w, r)
	text := w.Body.String()
	var got map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		a.t.Fatalf("%s %s: status %d, %v in %q", r.Method, r.URL.Path, w.Code, err, text)
	}
	if w.Code != status {
		a.t.Errorf("%s %s: status %d, want %d: %s", r.Method, r.URL.Path, w.Code, status, text)
	}
	if status >= 400 && (len(got) != 1 || got["message"] == nil) {
		a.t.Errorf("%s %s: error body %s", r.Method, r.URL.Path, text)
	}
	for _, s := range []string{alice, bob, "oidc-", "mgt_", secret, "sentinel"} {
		if strings.Contains(text, s) {
			a.t.Errorf("%s %s: %q in the body %s", r.Method, r.URL.Path, s, text)
		}
	}
	for name, v := range map[string]string{
		"Content-Type": "application/json", "Cache-Control": "no-store", "X-Content-Type-Options": "nosniff",
		"Content-Security-Policy": "sandbox", "Location": "", "Access-Control-Allow-Origin": "", "Set-Cookie": "",
	} {
		if w.Header().Get(name) != v {
			a.t.Errorf("%s %s: %s is %q, want %q", r.Method, r.URL.Path, name, w.Header().Get(name), v)
		}
	}
	retry := status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable
	if (w.Header().Get("Retry-After") != "") != retry || (w.Header().Get("WWW-Authenticate") != "") != (status == http.StatusUnauthorized) {
		a.t.Errorf("%s %s: status %d with headers %v", r.Method, r.URL.Path, status, w.Header())
	}
	return got
}

func TestHandlerOpenAndGet(t *testing.T) {
	db, _ := newDatabase(t)
	a := newAPI(t, db)
	r := a.request("mgt_alice", pullsPath, openBody)
	r.AddCookie(&http.Cookie{Name: "__Host-margit-forge-session", Value: "x"})
	got := a.want(r, http.StatusCreated)

	id, ok := got["id"].(string)
	if !ok {
		t.Fatalf("POST: got ID %v, want a string", got["id"])
	}
	pr := mustGet(t, db, id)
	if want := (pulls.Actor{AccountID: alice, Subject: issuer + "alice"}); pr.Opener != want || pr.Version.Author != want {
		t.Errorf("recorded %+v and %+v, want %+v", pr.Opener, pr.Version.Author, want)
	}
	created := pr.CreatedAt.UTC().Format(time.RFC3339Nano)
	version := map[string]any{
		"id": pr.Version.ID, "source_ref": "refs/heads/topic", "target_ref": "refs/heads/main",
		"source_oid": strings.Repeat("1", 40), "target_oid": strings.Repeat("2", 40), "merge_base_oid": strings.Repeat("3", 40),
		"created_at": created,
	}
	want := map[string]any{
		"id": pr.ID, "repository_id": repo, "title": "Add search", "state": "open", "created_at": created,
		"independent_review_eligible": false, "version": version,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("POST: got %v, want %v", got, want)
	}

	// The recorded version stays when a branch moves. Read access is enough.
	a.branches["refs/heads/topic"] = strings.Repeat("4", 40)
	version["outdated"] = true
	for _, tok := range []string{"mgt_bob", "mgt_ci"} {
		if got := a.want(a.request(tok, pullsPath+"/"+id, ""), http.StatusOK); !reflect.DeepEqual(got, want) {
			t.Errorf("GET as %s: got %v, want %v", tok, got, want)
		}
	}
	exec(t, db, `UPDATE margit_collaboration.pull_requests SET state = 'closed'`)
	if got := a.want(a.request("mgt_bob", pullsPath+"/"+id, ""), http.StatusOK); got["state"] != "closed" {
		t.Errorf("state %v, want closed", got["state"])
	}

	a.want(a.request("mgt_bob", "/-/forge/v1/repos/acme/other/pulls/"+id, ""), http.StatusNotFound)
	a.want(a.request("mgt_bob", pullsPath+"/"+pr.Version.ID, ""), http.StatusNotFound)

	// The ID belongs to the repository, whatever its name leads to now.
	a.repos["app"] = otherRepo
	a.want(a.request("mgt_bob", pullsPath+"/"+id, ""), http.StatusNotFound)
}

func TestHandlerOutdated(t *testing.T) {
	db, _ := newDatabase(t)
	a := newAPI(t, db)
	opened := a.want(a.request("mgt_alice", pullsPath, openBody), http.StatusCreated)
	id, ok := opened["id"].(string)
	if !ok {
		t.Fatalf("POST: got ID %v, want a string", opened["id"])
	}
	branches := maps.Clone(a.branches)
	const topic, main = "refs/heads/topic", "refs/heads/main"
	for name, tt := range map[string]struct {
		change   func()
		status   int
		outdated bool
	}{
		"current":        {func() {}, http.StatusOK, false},
		"source moved":   {func() { a.branches[topic] = strings.Repeat("4", 40) }, http.StatusOK, true},
		"target moved":   {func() { a.branches[main] = strings.Repeat("4", 40) }, http.StatusOK, true},
		"source deleted": {func() { delete(a.branches, topic) }, http.StatusOK, true},
		"target deleted": {func() { delete(a.branches, main) }, http.StatusOK, true},
		"unrelated":      {func() { a.answers["compare"] = refuse(http.StatusNotFound, "") }, http.StatusOK, true},
		"too large": {func() {
			a.answers["compare"] = func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(bytes.Repeat([]byte(" "), 16<<20+1)) }
		}, http.StatusOK, true},
		"busy":    {func() { a.answers["compare"] = refuse(http.StatusTooManyRequests, "") }, http.StatusTooManyRequests, false},
		"fails":   {func() { a.answers["compare"] = refuse(http.StatusInternalServerError, "") }, http.StatusServiceUnavailable, false},
		"no OIDs": {func() { a.branches[main] = "x" }, http.StatusServiceUnavailable, false},
	} {
		t.Run(name, func(t *testing.T) {
			a.branches, a.answers = maps.Clone(branches), map[string]http.HandlerFunc{}
			tt.change()
			got := a.want(a.request("mgt_bob", pullsPath+"/"+id, ""), tt.status)
			if tt.status != http.StatusOK {
				return
			}
			if v, ok := got["version"].(map[string]any); !ok || v["outdated"] != tt.outdated {
				t.Errorf("got %v, want outdated %v", got, tt.outdated)
			}
		})
	}
}

// Another attempt with the same key commits, and its branch is deleted, after
// the retry looked the key up and before it compares.
func TestHandlerConcurrentRetry(t *testing.T) {
	for name, tt := range map[string]struct {
		writer bool
		status int
	}{
		"committed":   {true, http.StatusCreated},
		"lost access": {false, http.StatusForbidden},
	} {
		t.Run(name, func(t *testing.T) {
			db, _ := newDatabase(t)
			original, retry := newAPI(t, db), newAPI(t, db)
			var first map[string]any
			retry.answers["compare"] = func(w http.ResponseWriter, r *http.Request) {
				first = original.want(original.request("mgt_alice", pullsPath, openBody), http.StatusCreated)
				retry.writers["mgt_alice"] = tt.writer
				refuse(http.StatusNotFound, "")(w, r)
			}
			got := retry.want(retry.request("mgt_alice", pullsPath, openBody), tt.status)
			if tt.status == http.StatusCreated && !reflect.DeepEqual(got, first) {
				t.Errorf("got %v, want %v", got, first)
			}
			wantRows(t, db, 1)
		})
	}
}

func TestHandlerReplay(t *testing.T) {
	db, _ := newDatabase(t)
	a := newAPI(t, db)
	first := a.want(a.request("mgt_alice", pullsPath, openBody), http.StatusCreated)

	delete(a.branches, "refs/heads/topic")
	exec(t, db, `UPDATE margit_collaboration.pull_requests SET state = 'closed'`)
	for _, tok := range []string{"mgt_alice", "mgt_alice-cli"} {
		if got := a.want(a.request(tok, pullsPath, openBody), http.StatusCreated); !reflect.DeepEqual(got, first) {
			t.Errorf("replay as %s: got %v, want %v", tok, got, first)
		}
	}
	if a.calls["compare"] != 1 {
		t.Errorf("%d comparisons, want 1", a.calls["compare"])
	}
	a.want(a.request("mgt_alice", pullsPath, strings.Replace(openBody, "search", "more", 1)), http.StatusConflict)

	// The key alone opens nothing.
	a.writers["mgt_alice"] = false
	a.want(a.request("mgt_alice", pullsPath, openBody), http.StatusForbidden)
	delete(a.callers, "mgt_alice")
	a.want(a.request("mgt_alice", pullsPath, openBody), http.StatusUnauthorized)

	// The key belongs to the opener, so another writer gets a new request, which
	// needs the deleted branch.
	a.writers["mgt_bob"] = true
	a.want(a.request("mgt_bob", pullsPath, openBody), http.StatusUnprocessableEntity)
	wantRows(t, db, 1)
}

// Nothing is stored unless the comparison and the second access check pass.
func TestHandlerCompareFails(t *testing.T) {
	db, _ := newDatabase(t)
	for name, tt := range map[string]struct {
		change func(*api)
		status int
	}{
		"no source branch": {func(a *api) { delete(a.branches, "refs/heads/topic") }, http.StatusUnprocessableEntity},
		"no target branch": {func(a *api) { delete(a.branches, "refs/heads/main") }, http.StatusUnprocessableEntity},
		"refused name":     {func(a *api) { a.answers["compare"] = refuse(http.StatusUnprocessableEntity, "") }, http.StatusUnprocessableEntity},
		"busy":             {func(a *api) { a.answers["compare"] = refuse(http.StatusTooManyRequests, "") }, http.StatusTooManyRequests},
		"no OIDs":          {func(a *api) { a.branches["refs/heads/main"] = "x" }, http.StatusServiceUnavailable},
		"other repository": {func(a *api) { a.afterCompare = func() { a.repos["app"] = otherRepo } }, http.StatusServiceUnavailable},
		"lost access":      {func(a *api) { a.afterCompare = func() { a.writers["mgt_alice"] = false } }, http.StatusForbidden},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAPI(t, db)
			tt.change(a)
			a.want(a.request("mgt_alice", pullsPath, openBody), tt.status)
			wantRows(t, db, 0)
		})
	}
}

// The database is nil, so a request that got past its checks would panic.
func TestHandlerRefusesCredentials(t *testing.T) {
	for name, change := range map[string]func(*http.Request){
		"none":        func(r *http.Request) { r.Header.Del("Authorization") },
		"cookie only": func(r *http.Request) { r.Header.Del("Authorization"); r.Header.Set("Cookie", "session=mgt_alice") },
		"Basic":       func(r *http.Request) { r.SetBasicAuth("x", "mgt_alice") },
		"two":         func(r *http.Request) { r.Header.Add("Authorization", "Bearer mgt_alice") },
		"no token":    func(r *http.Request) { r.Header.Set("Authorization", "Bearer ") },
		"malformed":   func(r *http.Request) { r.Header.Set("Authorization", "Bearer mgt alice") },
		"in query":    func(r *http.Request) { r.Header.Del("Authorization"); r.URL.RawQuery = "access_token=mgt_alice" },
	} {
		t.Run(name, func(t *testing.T) {
			a := newAPI(t, nil)
			for _, r := range []*http.Request{a.request("mgt_alice", pullsPath, openBody), a.request("mgt_alice", pullsPath+"/"+repo, "")} {
				change(r)
				a.want(r, http.StatusUnauthorized)
			}
			if len(a.calls) != 0 {
				t.Errorf("storage was called: %v", a.calls)
			}
		})
	}

	a := newAPI(t, nil)
	a.want(a.request("mgt_unknown", pullsPath, openBody), http.StatusUnauthorized)
	a.want(a.request("mgt_unknown", pullsPath+"/"+repo, ""), http.StatusUnauthorized)
	for _, tok := range []string{"mgt_bob", "mgt_unbound", "mgt_ci", "mgt_robot"} {
		a.want(a.request(tok, pullsPath, openBody), http.StatusForbidden)
	}
}

func TestHandlerRefusesInput(t *testing.T) {
	a := newAPI(t, nil)
	header := func(name string, values ...string) func(*http.Request) {
		return func(r *http.Request) { r.Header[http.CanonicalHeaderKey(name)] = values }
	}
	none := func(*http.Request) {}
	open := func(title, source, target string) string {
		return fmt.Sprintf(`{"title":%q,"source_ref":%q,"target_ref":%q}`, title, source, target)
	}
	const topic, main = "refs/heads/topic", "refs/heads/main"
	for name, tt := range map[string]struct {
		body   string
		change func(*http.Request)
		status int
	}{
		"no key":            {openBody, header("Idempotency-Key"), http.StatusBadRequest},
		"two keys":          {openBody, header("Idempotency-Key", "a", "b"), http.StatusBadRequest},
		"empty key":         {openBody, header("Idempotency-Key", ""), http.StatusUnprocessableEntity},
		"long key":          {openBody, header("Idempotency-Key", strings.Repeat("k", 256)), http.StatusUnprocessableEntity},
		"form":              {openBody, header("Content-Type", "application/x-www-form-urlencoded"), http.StatusUnsupportedMediaType},
		"not JSON":          {"x", none, http.StatusBadRequest},
		"null":              {"null", none, http.StatusBadRequest},
		"list":              {"[]", none, http.StatusBadRequest},
		"two objects":       {openBody + "{}", none, http.StatusBadRequest},
		"repeated field":    {strings.Replace(openBody, "{", `{"title":"x",`, 1), none, http.StatusBadRequest},
		"not UTF-8":         {strings.Replace(openBody, "topic", "caf\xe9", 1), none, http.StatusBadRequest},
		"author account":    {strings.Replace(openBody, "{", `{"author_account_id":"x",`, 1), none, http.StatusBadRequest},
		"opener":            {strings.Replace(openBody, "{", `{"opener":"x",`, 1), none, http.StatusBadRequest},
		"commit ID":         {strings.Replace(openBody, "{", `{"source_oid":"x",`, 1), none, http.StatusBadRequest},
		"large body":        {openBody + strings.Repeat(" ", 16<<10), none, http.StatusRequestEntityTooLarge},
		"no fields":         {"{}", none, http.StatusUnprocessableEntity},
		"long title":        {open(strings.Repeat("é", 257), topic, main), none, http.StatusUnprocessableEntity},
		"same branch":       {open("x", main, main), none, http.StatusUnprocessableEntity},
		"short source name": {open("x", "topic", main), none, http.StatusUnprocessableEntity},
		"target is a tag":   {open("x", topic, "refs/tags/v1"), none, http.StatusUnprocessableEntity},
		"commit as source":  {open("x", strings.Repeat("1", 40), main), none, http.StatusUnprocessableEntity},
		"long source":       {open("x", topic+strings.Repeat("x", 1000), main), none, http.StatusUnprocessableEntity},
	} {
		t.Run(name, func(t *testing.T) {
			r := a.request("mgt_alice", pullsPath, tt.body)
			tt.change(r)
			a.want(r, tt.status)
		})
	}
	if len(a.calls) != 0 {
		t.Errorf("storage was called: %v", a.calls)
	}
}

// The longest title and refs fit in a body with every character escaped.
func TestHandlerLongestInput(t *testing.T) {
	a := newAPI(t, nil)
	escaped := func(s string) string { return strings.Repeat(`\u0061`, 1000-len("refs/heads/")-len(s)) + s }
	body := `{"title":"` + strings.Repeat(`\ud83d\ude00`, 256) + `","source_ref":"refs/heads/` + escaped("s") + `","target_ref":"refs/heads/` + escaped("t") + `"}`

	// mgt_bob can't write, so the request passed the checks of its input.
	a.want(a.request("mgt_bob", pullsPath, body), http.StatusForbidden)
}

func TestHandlerStorageFails(t *testing.T) {
	const busy, down = http.StatusTooManyRequests, http.StatusServiceUnavailable

	// The fake counts a request for this path under the empty step.
	redirect := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "/stolen")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}
	for name, tt := range map[string]struct {
		step   string
		answer http.HandlerFunc
		status int
	}{
		"caller unknown route": {"caller", refuse(http.StatusNotFound, ""), down},
		"caller busy":          {"caller", refuse(busy, ""), busy},
		"caller fails":         {"caller", refuse(http.StatusInternalServerError, ""), down},
		"caller malformed":     {"caller", func(w http.ResponseWriter, _ *http.Request) { reply(w, http.StatusOK, map[string]any{}) }, down},
		"caller redirect":      {"caller", redirect, down},
		"repo missing":         {"repo", refuse(http.StatusNotFound, ""), http.StatusNotFound},
		"repo denied":          {"repo", refuse(http.StatusForbidden, ""), http.StatusForbidden},
		"repo fails":           {"repo", refuse(http.StatusInternalServerError, ""), down},
		"repo malformed":       {"repo", func(w http.ResponseWriter, _ *http.Request) { reply(w, http.StatusOK, map[string]any{}) }, down},
		"repo redirect":        {"repo", redirect, down},
		"active unknown route": {"active", refuse(http.StatusNotFound, ""), down},
		"active busy":          {"active", refuse(busy, ""), busy},
		"active wrong secret":  {"active", refuse(http.StatusForbidden, client.CodeInvalidReviewerClient), down},
		"active redirect":      {"active", redirect, down},
		"active other repository": {"active", func(w http.ResponseWriter, _ *http.Request) {
			reply(w, http.StatusOK, map[string]any{"repository_id": otherRepo, "account_ids": []string{}})
		}, down},
	} {
		t.Run(name, func(t *testing.T) {
			a := newAPI(t, nil)
			a.answers[tt.step] = tt.answer
			a.want(a.request("mgt_alice", pullsPath, openBody), tt.status)
			if tt.step != "active" {
				a.want(a.request("mgt_alice", pullsPath+"/"+repo, ""), tt.status)
			}
			if (a.log.Len() > 0) != (tt.status == down) {
				t.Errorf("status %d with the log %q", tt.status, a.log.String())
			}
			if a.calls[""] != 0 {
				t.Error("a redirect was followed")
			}
		})
	}
}

func TestHandlerWithoutDatabase(t *testing.T) {
	cfg, err := pgx.ParseConfig("host=127.0.0.1 user=sentinel dbname=sentinel sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	db := stdlib.OpenDB(*cfg)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	a := newAPI(t, db)
	a.want(a.request("mgt_alice", pullsPath, openBody), http.StatusServiceUnavailable)
	a.want(a.request("mgt_bob", pullsPath+"/"+repo, ""), http.StatusServiceUnavailable)
	if a.calls["compare"] != 0 {
		t.Error("the branches were compared without a lookup of the key")
	}
	for _, route := range []string{"POST /-/forge/v1/repos/{org}/{repo}/pulls", "GET /-/forge/v1/repos/{org}/{repo}/pulls/{id}"} {
		if !strings.Contains(a.log.String(), `"route":"`+route+`"`) {
			t.Errorf("no route %q in the log:\n%s", route, a.log.String())
		}
	}
}

func TestHandlerPaths(t *testing.T) {
	a := newAPI(t, nil)
	for _, path := range []string{
		pullsPath, pullsPath + "/", pullsPath + "/" + repo + "/versions", "/-/forge/v1/", "/-/forge/v1/repos/acme//pulls/" + repo,
		"/-/forge/v1/repos/x/../acme/app/pulls/" + repo, "/-/forge/v1/repos/acme/%2e%2e/pulls/" + repo,
	} {
		a.want(a.request("mgt_alice", path, ""), http.StatusNotFound)
	}
	if len(a.calls) != 0 {
		t.Errorf("storage was called: %v", a.calls)
	}

	// These names would reach another route of storage.
	a.want(a.request("mgt_alice", "/-/forge/v1/repos/acme/app%2Fcompare/pulls/"+repo, ""), http.StatusNotFound)
	a.want(a.request("mgt_alice", "/-/forge/v1/repos/acme/missing/pulls/"+repo, ""), http.StatusNotFound)
	a.want(a.request("mgt_alice", pullsPath+"/not-a-ulid", ""), http.StatusNotFound)
	if want := map[string]int{"caller": 3, "repo": 2}; !maps.Equal(a.calls, want) {
		t.Errorf("calls %v, want %v", a.calls, want)
	}
}

func TestReplay(t *testing.T) {
	db, _ := newDatabase(t)
	r := request()
	if got, err := pulls.Replay(t.Context(), db, r); !errors.Is(err, pulls.ErrNotFound) {
		t.Errorf("before Open: got %+v, %v, want ErrNotFound", got, err)
	}
	first := mustOpen(t, db, r)
	if got, err := pulls.Replay(t.Context(), db, moved(r)); err != nil || got != first {
		t.Errorf("got %+v, %v, want %+v", got, err, first)
	}
	r.Title = "Other"
	if got, err := pulls.Replay(t.Context(), db, r); !errors.Is(err, pulls.ErrConflict) {
		t.Errorf("other title: got %+v, %v, want ErrConflict", got, err)
	}
	r.Title = ""
	if got, err := pulls.Replay(t.Context(), nil, r); !errors.Is(err, pulls.ErrInvalid) {
		t.Errorf("no title: got %+v, %v, want ErrInvalid", got, err)
	}
}
