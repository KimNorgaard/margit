package pulls_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/pkg/client"
)

const (
	pullsPath = "/-/forge/v1/repos/acme/app/pulls"
	openBody  = `{"title":"Add search","source_ref":"refs/heads/topic","target_ref":"refs/heads/main"}`

	// noDiff has well-formed IDs that name nothing.
	noDiff      = pullsPath + "/" + repo + "/versions/" + repo + "/diff"
	noFile      = noDiff + "/file?path=a"
	noComments  = pullsPath + "/" + repo + "/versions/" + repo + "/comments"
	commentPath = pullsPath + "/" + repo + "/comments"
	commentJSON = `{"version_id":"` + repo + `","body":"Why?"}`
	closePath   = pullsPath + "/" + repo + "/close"
	closeJSON   = `{"version_id":"` + repo + `"}`

	// A refresh has the body of a close. A GET of its path lists the versions.
	refreshPath = pullsPath + "/" + repo + "/versions"

	intentPath        = "/-/forge/v1/repos/acme/app/write-intent"
	checkedIntentPath = intentPath + "/checked"
)

// A restore replaces csrfKey with newKey.
var csrfKey, newKey = [32]byte{1}, [32]byte{2}

// comparisonHeaders are on every successful diff and on nothing else.
var comparisonHeaders = []string{"Margit-Source-Ref-Raw", "Margit-Target-Ref-Raw", "Margit-Source-Oid", "Margit-Target-Oid", "Margit-Merge-Base"}

// readPaths has one path of each route that reads.
var readPaths = []string{pullsPath, pullsPath + "/" + repo, noDiff, noFile, noComments, refreshPath}

var secret = strings.Repeat("s", 43)

// fakeStorage answers the six Storage API routes that the handler uses, but has
// no patches of its own. Every caller it knows can read every repository. A test
// changes its fields only between requests, in afterRefs or afterCompare, or
// while it holds mu.
type fakeStorage struct {
	t  *testing.T
	mu sync.Mutex

	callers  map[string]map[string]any // by token
	writers  map[string]bool           // by token
	repos    map[string]string         // IDs by name
	branches map[string]string         // OIDs by full ref
	base     string                    // the merge base in every comparison of branches

	// answers replace the answer to a step: caller, repo, active, refs, compare or
	// file.
	answers      map[string]http.HandlerFunc
	afterRefs    func()
	afterCompare func()
	calls        map[string]int

	// review is what a comparison with review=true says, and nil for a server that
	// predates it. registrations answers the registration routes, without mu.
	review        any
	registrations http.Handler

	// moved answers the route for moved versions, without mu.
	moved http.Handler

	// sessions answers the session routes, without mu, and merges those that send,
	// cancel and look up a merge.
	sessions http.Handler
	merges   http.Handler
	srv      *httptest.Server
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
		base:     strings.Repeat("3", 40),
		answers:  map[string]http.HandlerFunc{},
		calls:    map[string]int{},
	}
	srv := httptest.NewTLSServer(f)
	t.Cleanup(srv.Close)
	f.srv = srv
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
	if f.moved != nil && r.URL.Path == movedPath {
		f.moved.ServeHTTP(w, r)
		return
	}
	if f.registrations != nil && strings.HasPrefix(r.URL.Path, reviewPath) {
		f.registrations.ServeHTTP(w, r)
		return
	}
	if f.sessions != nil && strings.HasPrefix(r.URL.Path, sessionPath) {
		f.sessions.ServeHTTP(w, r)
		return
	}
	if f.merges != nil && strings.HasPrefix(r.URL.Path, mergesPath) {
		f.merges.ServeHTTP(w, r)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()

	name, route, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/-/api/v1/repos/acme/"), "/")
	step := map[string]string{"": "repo", "active-accounts": "active", "refs": "refs", "compare": "compare", "compare/file": "file"}[route]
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
	case step == "refs":
		f.listRefs(w, r)
		if f.afterRefs != nil {
			f.afterRefs()
		}
	case step == "file":
		refuse(http.StatusNotFound, "")(w, r)
	default:
		q := r.URL.Query()
		base, head := f.branches[q.Get("base")], f.branches[q.Get("head")]
		if base == "" || head == "" {
			refuse(http.StatusNotFound, "")(w, r)
			return
		}
		cmp := map[string]any{
			"base_oid": base, "head_oid": head, "merge_base": f.base,
			"ahead_by": 1, "behind_by": 1, "commits": []any{map[string]any{"oid": head}}, "files": []any{}, "truncated": false,
		}
		if q.Has("review") {
			f.calls["review"]++
			if f.review != nil {
				cmp["review"] = f.review
			}
		}
		reply(w, http.StatusOK, cmp)
		if f.afterCompare != nil {
			f.afterCompare()
		}
	}
}

// listRefs answers the first page of the branches, and fails the test for any
// other request.
func (f *fakeStorage) listRefs(w http.ResponseWriter, r *http.Request) {
	const query = "limit=100&prefix=refs%2Fheads%2F"
	if r.URL.RawQuery != query {
		f.t.Errorf("refs got the query %q, want %q", r.URL.RawQuery, query)
	}

	// Tests of diffs add OIDs to branches, for the revisions of compare.
	names := slices.DeleteFunc(slices.Sorted(maps.Keys(f.branches)), func(name string) bool { return !strings.HasPrefix(name, "refs/heads/") })
	if len(names) > 100 {
		names = names[:100]
		next := url.Values{"limit": {"100"}, "prefix": {"refs/heads/"}, "cursor": {names[99]}}
		w.Header().Set("Link", "<"+r.URL.Path+"?"+next.Encode()+`>; rel="next"`)
	}
	refs := make([]any, len(names))
	for i, name := range names {
		refs[i] = map[string]any{"name": name, "name_raw": []byte(name), "oid": f.branches[name]}
	}
	reply(w, http.StatusOK, map[string]any{"refs": refs})
}

// api is a handler with its fake storage and its log.
type api struct {
	*fakeStorage
	client  *client.Client
	handler http.Handler
	key     [32]byte // the CSRF key of handler
	forge   string   // the forge's own credential of handler
	log     bytes.Buffer
	link    string // the Link header of the last response

	automatic bool // whether handler has automatic versions
}

// newAPI checks after the test that the log names no person, organization or
// repository and holds no credential or text from storage.
func newAPI(t *testing.T, db *sql.DB) *api {
	t.Helper()
	f, c := newStorage(t)
	a := &api{fakeStorage: f, client: c}
	a.useKey(db, csrfKey)
	t.Cleanup(func() {
		for _, s := range []string{alice, bob, repo, otherRepo, issuer, "acme", "mgt_", secret, "sentinel", pulls.WriteIntent(a.key, alice, repo)} {
			if strings.Contains(a.log.String(), s) {
				t.Errorf("%q in the log:\n%s", s, a.log.String())
			}
		}
	})
	return a
}

// useKey replaces the pod with one that has another database or CSRF key, and no
// merge route.
func (a *api) useKey(db *sql.DB, key [32]byte) { a.usePod(db, key, false) }

func (a *api) usePod(db *sql.DB, key [32]byte, merges bool) {
	a.key = key
	a.handler = pulls.NewHandler(db, a.client, secret, a.forge, key, merges, a.automatic, slog.New(slog.NewJSONHandler(&a.log, nil)))
}

// setIntent gives r the current intent value of tok's account for the repository
// in its path.
func (a *api) setIntent(r *http.Request, tok string) {
	name, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/-/forge/v1/repos/acme/"), "/")
	account, ok := a.callers[tok]["account_id"].(string)
	if !ok {
		account = "" // The caller has none, so any value is refused.
	}
	r.Header.Set("Margit-Write-Intent", pulls.WriteIntent(a.key, account, a.repos[name]))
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
		a.setIntent(r, tok)
	}
	return r
}

// sentHeader returns the header as the client gets it. w.Header() also has what the
// handler changed after it sent the status.
func sentHeader(w *httptest.ResponseRecorder) http.Header {
	resp := w.Result()
	_ = resp.Body.Close()
	return resp.Header
}

// want sends r, checks the status and the headers, and returns the body. An
// error body has only a message, and no body identifies a person.
func (a *api) want(r *http.Request, status int) map[string]any {
	a.t.Helper()
	w := httptest.NewRecorder()
	a.handler.ServeHTTP(w, r)
	header := sentHeader(w)
	a.link = header.Get("Link")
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
		if header.Get(name) != v {
			a.t.Errorf("%s %s: %s is %q, want %q", r.Method, r.URL.Path, name, header.Get(name), v)
		}
	}
	diff := strings.HasSuffix(r.URL.Path, "/diff") || strings.HasSuffix(r.URL.Path, "/diff/file")
	for _, name := range comparisonHeaders {
		if n := len(header.Values(name)); (n == 1) != (diff && w.Code == http.StatusOK) || n > 1 {
			a.t.Errorf("%s %s: status %d with %d headers %s", r.Method, r.URL.Path, w.Code, n, name)
		}
	}
	retry := status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable
	if (header.Get("Retry-After") != "") != retry || (header.Get("WWW-Authenticate") != "") != (status == http.StatusUnauthorized) {
		a.t.Errorf("%s %s: status %d with headers %v", r.Method, r.URL.Path, status, header)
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
		"description": "", "description_revision": 1.0,
		"independent_review_eligible": false, "version": version,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("POST: got %v, want %v", got, want)
	}

	// The recorded version stays when a branch moves. Read access is enough.
	a.branches["refs/heads/topic"] = strings.Repeat("4", 40)
	version["outdated"], version["source_moved"], version["target_moved"], version["fast_forward"] = true, true, nil, "rebase_needed"
	version["fast_forward_reason"] = nil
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

// addBranches adds a page of branches named after prefix.
func (f *fakeStorage) addBranches(prefix string) {
	for i := range 100 {
		f.branches[fmt.Sprintf("refs/heads/%s%03d", prefix, i)] = strings.Repeat("9", 40)
	}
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
	moved := strings.Repeat("4", 40)
	tooLarge := func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(bytes.Repeat([]byte(" "), 16<<20+1)) }

	// item is a branch in a hand-written page, with its name in base64.
	item := func(name, oid string) string {
		return fmt.Sprintf(`{"name":"x","name_raw":%q,"oid":%q}`, base64.StdEncoding.EncodeToString([]byte(name)), oid)
	}
	mainItem, topicItem := item(main, branches[main]), item(topic, branches[topic])
	page := func(body string) func() {
		return func() {
			a.answers["refs"] = func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }
		}
	}

	// Both branches are current, so only the length of the page is wrong.
	oversized := append(make([]string, 0, 101), mainItem, topicItem)
	for i := range 99 {
		oversized = append(oversized, item(fmt.Sprintf("refs/heads/u%03d", i), moved))
	}

	for name, tt := range map[string]struct {
		change   func()
		compares int
		status   int
		outdated bool
	}{
		"current":        {func() {}, 0, http.StatusOK, false},
		"source moved":   {func() { a.branches[topic] = moved }, 1, http.StatusOK, true},
		"target moved":   {func() { a.branches[main] = moved }, 1, http.StatusOK, true},
		"source deleted": {func() { delete(a.branches, topic) }, 0, http.StatusOK, true},
		"target deleted": {func() { delete(a.branches, main) }, 0, http.StatusOK, true},
		"both deleted":   {func() { clear(a.branches) }, 0, http.StatusOK, true},

		// The tips answer it, however large their comparison is.
		"current, comparison too large": {func() { a.answers["compare"] = tooLarge }, 0, http.StatusOK, false},

		// Names that differ only in bytes that aren't UTF-8 have the same name.
		"only raw name differs": {page(`{"refs":[` + mainItem + `,` + item(topic+"\xff", branches[topic]) + `]}`), 0, http.StatusOK, true},

		// The first page has main and not topic.
		"many, current":        {func() { a.addBranches("n") }, 1, http.StatusOK, false},
		"many, target moved":   {func() { a.addBranches("n"); a.branches[main] = moved }, 1, http.StatusOK, true},
		"many, source moved":   {func() { a.addBranches("n"); a.branches[topic] = moved }, 1, http.StatusOK, true},
		"many, source deleted": {func() { a.addBranches("n"); a.addBranches("o"); delete(a.branches, topic) }, 1, http.StatusOK, true},

		// The missing branch would come before the last one of the first page.
		"many, target deleted before last": {func() { a.addBranches("n"); delete(a.branches, main) }, 0, http.StatusOK, true},
		"many, source deleted before last": {func() { a.addBranches("z"); delete(a.branches, topic) }, 0, http.StatusOK, true},

		// main moves between the two answers, and only the second one counts.
		"many, target moved after the list": {func() {
			a.addBranches("n")
			a.afterRefs = func() { a.branches[main] = moved }
		}, 1, http.StatusOK, true},

		// The first page has neither branch.
		"far, current":   {func() { a.addBranches("a") }, 1, http.StatusOK, false},
		"far, unrelated": {func() { a.addBranches("a"); a.answers["compare"] = refuse(http.StatusNotFound, "") }, 1, http.StatusOK, true},
		"far, too large": {func() { a.addBranches("a"); a.answers["compare"] = tooLarge }, 1, http.StatusOK, true},
		"far, busy":      {func() { a.addBranches("a"); a.answers["compare"] = refuse(http.StatusTooManyRequests, "") }, 1, http.StatusTooManyRequests, false},
		"far, fails":     {func() { a.addBranches("a"); a.answers["compare"] = refuse(http.StatusInternalServerError, "") }, 1, http.StatusServiceUnavailable, false},
		"far, no OIDs":   {func() { a.addBranches("a"); a.branches[main] = "x" }, 1, http.StatusServiceUnavailable, false},
		"far, zero OID":  {func() { a.addBranches("a"); a.branches[main] = strings.Repeat("0", 40) }, 1, http.StatusServiceUnavailable, false},

		// A failed or malformed list isn't retried as a comparison.
		"list unauthorized":   {func() { a.answers["refs"] = refuse(http.StatusUnauthorized, "") }, 0, http.StatusUnauthorized, false},
		"list forbidden":      {func() { a.answers["refs"] = refuse(http.StatusForbidden, "") }, 0, http.StatusForbidden, false},
		"list not found":      {func() { a.answers["refs"] = refuse(http.StatusNotFound, "") }, 0, http.StatusNotFound, false},
		"list busy":           {func() { a.answers["refs"] = refuse(http.StatusTooManyRequests, "") }, 0, http.StatusTooManyRequests, false},
		"list fails":          {func() { a.answers["refs"] = refuse(http.StatusInternalServerError, "") }, 0, http.StatusServiceUnavailable, false},
		"list too large":      {func() { a.answers["refs"] = tooLarge }, 0, http.StatusServiceUnavailable, false},
		"list not JSON":       {page("x"), 0, http.StatusServiceUnavailable, false},
		"list without refs":   {page("{}"), 0, http.StatusServiceUnavailable, false},
		"list with null refs": {page(`{"refs":null}`), 0, http.StatusServiceUnavailable, false},
		"no raw name":         {page(`{"refs":[{"name":"refs/heads/main","oid":"` + branches[main] + `"}]}`), 0, http.StatusServiceUnavailable, false},
		"no OID":              {func() { a.branches[main] = "" }, 0, http.StatusServiceUnavailable, false},
		"malformed OID":       {func() { a.branches[main] = "x" }, 0, http.StatusServiceUnavailable, false},
		"zero OID":            {func() { a.branches[topic] = strings.Repeat("0", 40) }, 0, http.StatusServiceUnavailable, false},
		"101 branches":        {page(`{"refs":[` + strings.Join(oversized, ",") + `]}`), 0, http.StatusServiceUnavailable, false},
		"bare prefix":         {page(`{"refs":[` + item("refs/heads/", moved) + `,` + mainItem + `,` + topicItem + `]}`), 0, http.StatusServiceUnavailable, false},
		"other prefix":        {page(`{"refs":[` + mainItem + `,` + topicItem + `,` + item("refs/tags/v1", moved) + `]}`), 0, http.StatusServiceUnavailable, false},
		"repeated":            {page(`{"refs":[` + mainItem + `,` + mainItem + `,` + topicItem + `]}`), 0, http.StatusServiceUnavailable, false},
		"unordered":           {page(`{"refs":[` + topicItem + `,` + mainItem + `]}`), 0, http.StatusServiceUnavailable, false},
		"malformed link": {func() {
			a.answers["refs"] = func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Link", `</-/api/v1/caller?cursor=x>; rel="next"`)
				_, _ = w.Write([]byte(`{"refs":[` + mainItem + `,` + topicItem + `]}`))
			}
		}, 0, http.StatusServiceUnavailable, false},
	} {
		t.Run(name, func(t *testing.T) {
			a.branches, a.answers, a.afterRefs = maps.Clone(branches), map[string]http.HandlerFunc{}, nil
			tt.change()
			clear(a.calls)
			got := a.want(a.request("mgt_bob", pullsPath+"/"+id, ""), tt.status)
			calls := map[string]int{"caller": 1, "repo": 1, "refs": 1}
			if tt.compares != 0 {
				calls["compare"] = tt.compares
			}
			if tt.status == http.StatusOK {
				calls["repo"] = 2 // The last check of read access.
			}
			if !maps.Equal(a.calls, calls) {
				t.Errorf("storage calls %v, want %v", a.calls, calls)
			}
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

// open opens a pull request as mgt_alice and returns its body, its ID and the
// path of its diff.
func (a *api) open(path, key string) (body map[string]any, id, diff string) {
	a.t.Helper()
	r := a.request("mgt_alice", path, openBody)
	r.Header.Set("Idempotency-Key", key)
	body = a.want(r, http.StatusCreated)
	id, ok := body["id"].(string)
	if !ok {
		a.t.Fatalf("POST: got ID %v, want a string", body["id"])
	}
	version, ok := body["version"].(map[string]any)
	if !ok {
		a.t.Fatalf("POST: got version %v, want an object", body["version"])
	}
	return body, id, fmt.Sprintf("%s/%s/versions/%v/diff", path, id, version["id"])
}

func TestHandlerList(t *testing.T) {
	db, _ := newDatabase(t)
	a := newAPI(t, db)
	if got := a.want(a.request("mgt_bob", pullsPath, ""), http.StatusOK); !reflect.DeepEqual(got, map[string]any{"pull_requests": []any{}}) {
		t.Errorf("empty list: got %v", got)
	}

	want := map[string]any{}
	for _, key := range []string{"key-1", "key-2", "key-3"} {
		body, id, _ := a.open(pullsPath, key)
		delete(body, "description")
		want[id] = body
	}
	a.open("/-/forge/v1/repos/acme/other/pulls", "key-1")

	// IDs of one millisecond are in random order, so the test sorts them.
	ids := slices.Sorted(maps.Keys(want))
	slices.Reverse(ids)
	for i, state := range []string{"merging", "closed", "merged"} {
		exec(t, db, `UPDATE margit_collaboration.pull_requests SET state = $2 WHERE id = $1`, ids[i], state)
		if body, ok := want[ids[i]].(map[string]any); ok {
			body["state"] = state
		}
	}

	// The list has what was recorded, whatever happened to the branches since.
	a.branches["refs/heads/topic"] = strings.Repeat("4", 40)
	compared := a.calls["compare"]
	for query, pages := range map[string][][]string{
		"":         {ids},
		"?limit=3": {ids},
		"?limit=2": {ids[:2], ids[2:]},
	} {
		path := pullsPath + query
		for i, page := range pages {
			items := []any{}
			for _, id := range page {
				items = append(items, want[id])
			}
			if got := a.want(a.request("mgt_bob", path, ""), http.StatusOK); !reflect.DeepEqual(got["pull_requests"], items) {
				t.Errorf("%q, page %d: got %v, want %v", query, i, got, items)
			}
			link := ""
			if i < len(pages)-1 {
				path = pullsPath + "?cursor=" + page[len(page)-1] + "&limit=2"
				link = "<" + path + `>; rel="next"`
			}
			if a.link != link {
				t.Errorf("%q, page %d: Link %q, want %q", query, i, a.link, link)
			}
		}
	}
	if a.calls["compare"] != compared {
		t.Error("a list compared branches")
	}
}

// comment returns a request to comment on a version as tok.
func (a *api) comment(tok, key, pull, version, text string) *http.Request {
	r := a.request(tok, pullsPath+"/"+pull+"/comments", fmt.Sprintf(`{"version_id":%q,"body":%q}`, version, text))
	r.Header.Set("Idempotency-Key", key)
	return r
}

// commentsOf returns the path of the comments on the version whose diff is at
// diff, and the version's ID.
func commentsOf(diff string) (list, version string) {
	dir := strings.TrimSuffix(diff, "/diff")
	return dir + "/comments", dir[strings.LastIndex(dir, "/")+1:]
}

func TestHandlerComment(t *testing.T) {
	db, _ := newDatabase(t)
	a := newAPI(t, db)
	_, id, diff := a.open(pullsPath, "open-1")
	_, otherID, otherDiff := a.open(pullsPath, "open-2")
	list, version := commentsOf(diff)
	otherList, otherVersion := commentsOf(otherDiff)

	none := map[string]any{"comments": []any{}}
	if got := a.want(a.request("mgt_ci", list, ""), http.StatusOK); !reflect.DeepEqual(got, none) {
		t.Errorf("no comments: got %v, want %v", got, none)
	}

	// The version is found only under its own repository and pull request. The
	// refused requests leave their key free.
	a.writers["mgt_bob"] = true
	const text = "Caf\u00e9?\n\nSee `a`."
	elsewhere := a.comment("mgt_bob", "key-1", id, version, text)
	elsewhere.URL.Path = strings.Replace(elsewhere.URL.Path, "/app/", "/other/", 1)
	a.setIntent(elsewhere, "mgt_bob")
	for _, r := range []*http.Request{
		elsewhere,
		a.comment("mgt_bob", "key-1", otherID, version, text),
		a.comment("mgt_bob", "key-1", id, otherVersion, text),
		a.comment("mgt_bob", "key-1", id, repo, text),
		a.comment("mgt_bob", "key-1", "not-a-ulid", version, text),
		a.request("mgt_bob", strings.Replace(list, "/app/", "/other/", 1), ""),
		a.request("mgt_bob", strings.Replace(list, id, otherID, 1), ""),
		a.request("mgt_bob", strings.Replace(list, version, otherVersion, 1), ""),
		a.request("mgt_bob", strings.Replace(list, version, "not-a-ulid", 1), ""),
	} {
		a.want(r, http.StatusNotFound)
	}

	// A closed pull request still takes comments.
	exec(t, db, `UPDATE margit_collaboration.pull_requests SET state = 'closed'`)
	first := a.want(a.comment("mgt_bob", "key-1", id, version, text), http.StatusCreated)
	ref := pulls.VersionRef{RepositoryID: repo, PullRequestID: id, VersionID: version}
	stored, _, err := pulls.ListComments(t.Context(), db, ref, "", 100)
	if err != nil || len(stored) != 1 {
		t.Fatalf("got %+v, %v, want one comment", stored, err)
	}
	if want := (pulls.Actor{AccountID: bob, Subject: issuer + "bob"}); stored[0].Author != want {
		t.Errorf("recorded the author %+v, want %+v", stored[0].Author, want)
	}
	want := map[string]any{"id": stored[0].ID, "body": text, "created_at": stored[0].CreatedAt.UTC().Format(time.RFC3339Nano)}
	if !reflect.DeepEqual(first, want) {
		t.Errorf("POST: got %v, want %v", first, want)
	}

	// Read access is enough to list, and the comment is only on its version.
	if got := a.want(a.request("mgt_ci", list, ""), http.StatusOK); !reflect.DeepEqual(got, map[string]any{"comments": []any{first}}) {
		t.Errorf("list: got %v, want only %v", got, first)
	}
	if got := a.want(a.request("mgt_ci", otherList, ""), http.StatusOK); !reflect.DeepEqual(got, none) {
		t.Errorf("other version: got %v, want %v", got, none)
	}
	if a.calls["compare"] != 2 {
		t.Errorf("%d comparisons, want only the 2 of opening", a.calls["compare"])
	}
}

func TestHandlerCommentPosition(t *testing.T) {
	db, _ := newDatabase(t)
	a := newAPI(t, db)
	pr := mustOpen(t, db, request())
	r := comment(pr)
	r.Position = pulls.Position{Path: "dir/\xff", Side: "new", Line: 1}
	root := mustComment(t, db, r)
	list := pullsPath + "/" + pr.ID + "/versions/" + pr.Version.ID + "/comments"
	a.want(a.request("mgt_ci", strings.Replace(list, "/app/", "/other/", 1), ""), http.StatusNotFound)
	want := map[string]any{
		"id": root.ID, "body": root.Body, "created_at": root.CreatedAt.UTC().Format(time.RFC3339Nano),
		"position": map[string]any{"path_raw": "ZGlyL/8=", "side": "new", "line": float64(1)},
	}
	if got := a.want(a.request("mgt_ci", list, ""), http.StatusOK); !reflect.DeepEqual(got, map[string]any{"comments": []any{want}}) {
		t.Errorf("list: got %v, want only %v", got, want)
	}

	// Clients that only know version comments can still reply without a position.
	reply := a.want(a.reply("reply", pr.ID, pr.Version.ID, root.ID), http.StatusCreated)
	if _, ok := reply["position"]; ok || reply["parent_id"] != root.ID {
		t.Errorf("reply to a line comment: got %v", reply)
	}
}

// reply returns a request to reply to the comment parent as mgt_alice.
func (a *api) reply(key, pull, version, parent string) *http.Request {
	r := a.request("mgt_alice", pullsPath+"/"+pull+"/comments", fmt.Sprintf(`{"version_id":%q,"parent_id":%q,"body":"Because."}`, version, parent))
	r.Header.Set("Idempotency-Key", key)
	return r
}

func TestHandlerReply(t *testing.T) {
	db, _ := newDatabase(t)
	a := newAPI(t, db)
	_, id, diff := a.open(pullsPath, "open-1")
	_, otherID, otherDiff := a.open(pullsPath, "open-2")
	list, version := commentsOf(diff)
	_, otherVersion := commentsOf(otherDiff)
	first := a.want(a.comment("mgt_alice", "key-1", id, version, "Why?"), http.StatusCreated)
	parent := fmt.Sprint(first["id"])
	refreshed, err := pulls.Refresh(t.Context(), db, pulls.RefreshRequest{
		Version: pulls.VersionRef{RepositoryID: repo, PullRequestID: id, VersionID: version},
		Author:  pulls.Actor{AccountID: bob, Subject: issuer + "bob"}, IdempotencyKey: "refresh",
		SourceOID: fmt.Sprintf("%040d", 4), TargetOID: fmt.Sprintf("%040d", 5), MergeBaseOID: fmt.Sprintf("%040d", 6),
	})
	if err != nil {
		t.Fatal(err)
	}

	// The parent is found only under its own version. The refused requests leave
	// their key free.
	for _, r := range []*http.Request{
		a.reply("key-2", id, refreshed.Version.ID, parent),
		a.reply("key-2", otherID, otherVersion, parent),
		a.reply("key-2", id, version, repo),
	} {
		a.want(r, http.StatusNotFound)
	}

	// The version of the parent need not be the current one.
	reply := a.want(a.reply("key-2", id, version, parent), http.StatusCreated)
	want := map[string]any{"id": reply["id"], "parent_id": parent, "body": "Because.", "created_at": reply["created_at"]}
	if !reflect.DeepEqual(reply, want) {
		t.Errorf("reply: got %v, want %v", reply, want)
	}
	if got := a.want(a.reply("key-2", id, version, parent), http.StatusCreated); !reflect.DeepEqual(got, reply) {
		t.Errorf("retry: got %v, want %v", got, reply)
	}
	nested := a.want(a.reply("key-3", id, version, fmt.Sprint(reply["id"])), http.StatusCreated)
	if nested["parent_id"] != reply["id"] {
		t.Errorf("reply to a reply: got %v, want the parent %v", nested, reply["id"])
	}

	// The parent is part of the request, and the conflict comes before a parent
	// that isn't found.
	for _, r := range []*http.Request{
		a.reply("key-1", id, version, parent),
		a.reply("key-2", id, version, fmt.Sprint(nested["id"])),
		a.reply("key-2", id, version, repo),
		a.comment("mgt_alice", "key-2", id, version, "Because."),
	} {
		a.want(r, http.StatusConflict)
	}

	// A null parent is none, so this is a retry of the first comment.
	null := a.request("mgt_alice", pullsPath+"/"+id+"/comments", fmt.Sprintf(`{"version_id":%q,"parent_id":null,"body":"Why?"}`, version))
	null.Header.Set("Idempotency-Key", "key-1")
	if got := a.want(null, http.StatusCreated); !reflect.DeepEqual(got, first) {
		t.Errorf("null parent: got %v, want %v", got, first)
	}

	// IDs of one millisecond are in random order, so the test sorts them.
	byID := func(x, y map[string]any) int { return strings.Compare(fmt.Sprint(x["id"]), fmt.Sprint(y["id"])) }
	all := make([]any, 0, 3)
	for _, c := range slices.SortedFunc(slices.Values([]map[string]any{first, reply, nested}), byID) {
		all = append(all, c)
	}
	if got := a.want(a.request("mgt_ci", list, ""), http.StatusOK); !reflect.DeepEqual(got, map[string]any{"comments": all}) {
		t.Errorf("list: got %v, want %v", got, all)
	}
}

// Lose the connection after inserting the comment and its key, before commit.
// The same handler must authorize the retry again and recover on a new connection.
func TestHandlerCommentInterrupted(t *testing.T) {
	db, cfg := newDatabase(t)
	stopped := false
	traced := cfg.Copy()
	traced.Tracer = afterQuery(func(sql string) {
		if stopped || !strings.Contains(sql, "INSERT INTO margit_collaboration.pull_request_comments") {
			return
		}
		if err := db.QueryRowContext(t.Context(), `
SELECT pg_terminate_backend(pid, 10000) FROM pg_stat_activity
WHERE datname = current_database() AND state = 'idle in transaction'`).Scan(&stopped); err != nil {
			t.Errorf("stop comment writer: %v", err)
		}
	})
	a := newAPI(t, connect(t, traced))
	_, id, diff := a.open(pullsPath, "open-1")
	list, version := commentsOf(diff)
	post := func() *http.Request { return a.comment("mgt_alice", "key-1", id, version, "Why?") }

	before := countRecords(t, db)
	a.want(post(), http.StatusServiceUnavailable)
	if !stopped {
		t.Fatal("did not stop the comment writer")
	}
	if got := countRecords(t, db); got != before {
		t.Fatalf("interrupted comment changed rows from %+v to %+v", before, got)
	}

	a.writers["mgt_alice"] = false
	a.want(post(), http.StatusForbidden)
	if got := countRecords(t, db); got != before {
		t.Fatalf("forbidden retry changed rows from %+v to %+v", before, got)
	}
	a.writers["mgt_alice"] = true
	first := a.want(post(), http.StatusCreated)
	if got := a.want(post(), http.StatusCreated); !reflect.DeepEqual(got, first) {
		t.Errorf("replay: got %v, want %v", got, first)
	}
	if got := a.want(a.request("mgt_bob", list, ""), http.StatusOK); !reflect.DeepEqual(got["comments"], []any{first}) {
		t.Errorf("list: got %v, want only %v", got, first)
	}
}

func TestAddCommentClient(t *testing.T) {
	db, _ := newDatabase(t)
	pr := mustOpen(t, db, request())
	a := newAPI(t, db)

	// Lose the first POST's reply, then replace the key as on restore.
	before := a.handler
	a.useKey(db, newKey)
	var restored atomic.Bool
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case restored.Load():
			a.handler.ServeHTTP(w, r)
		case r.Method == http.MethodPost:
			before.ServeHTTP(httptest.NewRecorder(), r)
			restored.Store(true)
			panic(http.ErrAbortHandler)
		default:
			before.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	forge, err := client.NewForge(srv.URL, "mgt_alice-cli", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	intent := func() string {
		t.Helper()
		value, err := forge.CheckedWriteIntent(ctx, "acme", "app", alice, repo)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	r := client.CommentRequest{
		PullRequestID: pr.ID, VersionID: pr.Version.ID, Body: "Why?",
		Intent: intent(), IdempotencyKey: "01JK0000000000000000000001",
	}
	if _, err := forge.AddComment(ctx, "acme", "app", r); !errors.Is(err, client.ErrOutcomeUnknown) {
		t.Fatalf("lost response: %v", err)
	}
	version := pulls.VersionRef{RepositoryID: repo, PullRequestID: pr.ID, VersionID: pr.Version.ID}
	stored, _, err := pulls.ListComments(ctx, db, version, "", 100)
	if err != nil || len(stored) != 1 {
		t.Fatalf("after lost response: %d comments, %v", len(stored), err)
	}
	if _, err := forge.AddComment(ctx, "acme", "app", r); !errors.Is(err, client.ErrWriteIntentStale) {
		t.Fatalf("old intent: %v", err)
	}
	r.Intent = intent()
	got, err := forge.AddComment(ctx, "acme", "app", r)
	if err != nil || got.ID != stored[0].ID || got.Body != r.Body || got.ParentID != "" {
		t.Fatalf("replay: got %+v, %v, want the stored comment", got, err)
	}
	r.ParentID, r.Body = got.ID, "Because."
	if _, err := forge.AddComment(ctx, "acme", "app", r); !errors.Is(err, client.ErrIdempotencyKeyReused) {
		t.Fatalf("reply with reused key: %v", err)
	}
	r.IdempotencyKey = "01JK0000000000000000000002"
	reply, err := forge.AddComment(ctx, "acme", "app", r)
	if err != nil || reply.ParentID != got.ID || reply.Body != r.Body || countRecords(t, db).comments != 2 {
		t.Fatalf("want only the comment and its reply, got %+v, %v", reply, err)
	}
}

func TestHandlerCommentReplay(t *testing.T) {
	db, _ := newDatabase(t)
	a := newAPI(t, db)
	opened, id, diff := a.open(pullsPath, "open-1")
	_, otherID, otherDiff := a.open(pullsPath, "open-2")
	list, version := commentsOf(diff)
	otherList, otherVersion := commentsOf(otherDiff)
	first := a.want(a.comment("mgt_alice", "key-1", id, version, "Why?"), http.StatusCreated)
	for _, tok := range []string{"mgt_alice", "mgt_alice-cli"} {
		if got := a.want(a.comment(tok, "key-1", id, version, "Why?"), http.StatusCreated); !reflect.DeepEqual(got, first) {
			t.Errorf("replay as %s: got %v, want %v", tok, got, first)
		}
	}
	a.want(a.comment("mgt_alice", "key-1", id, version, "Other"), http.StatusConflict)
	a.want(a.comment("mgt_alice", "key-1", otherID, otherVersion, "Why?"), http.StatusConflict)

	// The conflict comes before a version that isn't found, but not before a
	// malformed path. With an unused key the same version is 404.
	a.want(a.comment("mgt_alice", "key-1", otherID, version, "Why?"), http.StatusConflict)
	a.want(a.comment("mgt_alice", "key-1", id, repo, "Why?"), http.StatusConflict)
	a.want(a.comment("mgt_alice", "key-1", "not-a-ulid", version, "Why?"), http.StatusNotFound)
	a.want(a.comment("mgt_alice", "key-2", otherID, version, "Why?"), http.StatusNotFound)

	// Opening and commenting share the keys.
	a.want(a.comment("mgt_alice", "open-1", id, version, "Why?"), http.StatusConflict)
	a.want(a.request("mgt_alice", pullsPath, openBody), http.StatusConflict)
	if again, _, _ := a.open(pullsPath, "open-1"); !reflect.DeepEqual(again, opened) {
		t.Errorf("replay of opening: got %v, want %v", again, opened)
	}

	// The key alone reveals and adds nothing.
	a.writers["mgt_alice"] = false
	a.want(a.comment("mgt_alice", "key-1", id, version, "Why?"), http.StatusForbidden)
	delete(a.callers, "mgt_alice")
	a.want(a.comment("mgt_alice", "key-1", id, version, "Why?"), http.StatusUnauthorized)

	wantRows(t, db, 2)
	if got := a.want(a.request("mgt_bob", list, ""), http.StatusOK); !reflect.DeepEqual(got, map[string]any{"comments": []any{first}}) {
		t.Errorf("list: got %v, want only %v", got, first)
	}
	if got := a.want(a.request("mgt_bob", otherList, ""), http.StatusOK); !reflect.DeepEqual(got, map[string]any{"comments": []any{}}) {
		t.Errorf("other version: got %v, want no comments", got)
	}
}

func TestHandlerCommentPages(t *testing.T) {
	db, _ := newDatabase(t)
	a := newAPI(t, db)
	_, id, diff := a.open(pullsPath, "open-1")
	list, version := commentsOf(diff)
	want := map[string]any{}
	for _, key := range []string{"key-1", "key-2", "key-3"} {
		got := a.want(a.comment("mgt_alice", key, id, version, key), http.StatusCreated)
		want[fmt.Sprint(got["id"])] = got
	}

	// IDs of one millisecond are in random order, so the test sorts them.
	ids := slices.Sorted(maps.Keys(want))
	for query, pages := range map[string][][]string{
		"":         {ids},
		"?limit=3": {ids},
		"?limit=2": {ids[:2], ids[2:]},
	} {
		path := list + query
		for i, page := range pages {
			items := []any{}
			for _, commentID := range page {
				items = append(items, want[commentID])
			}
			if got := a.want(a.request("mgt_bob", path, ""), http.StatusOK); !reflect.DeepEqual(got["comments"], items) {
				t.Errorf("%q, page %d: got %v, want %v", query, i, got, items)
			}
			link := ""
			if i < len(pages)-1 {
				path = list + "?cursor=" + page[len(page)-1] + "&limit=2"
				link = "<" + path + `>; rel="next"`
			}
			if a.link != link {
				t.Errorf("%q, page %d: Link %q, want %q", query, i, a.link, link)
			}
		}
	}
}

// queryHook calls a function before each query is sent.
type queryHook func(sql string)

func (h queryHook) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	h(data.SQL)
	return ctx
}

func (queryHook) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// lostAccess has the ways in which a caller can lose the repository during a
// request, and the status that follows.
var lostAccess = map[string]struct {
	change func(*api)
	status int
}{
	"turned private":   {func(a *api) { a.answers["repo"] = refuse(http.StatusForbidden, "") }, http.StatusForbidden},
	"token revoked":    {func(a *api) { clear(a.callers) }, http.StatusUnauthorized},
	"name gone":        {func(a *api) { delete(a.repos, "app") }, http.StatusNotFound},
	"other repository": {func(a *api) { a.repos["app"] = otherRepo }, http.StatusServiceUnavailable},
	"storage fails":    {func(a *api) { a.answers["repo"] = refuse(http.StatusInternalServerError, "") }, http.StatusServiceUnavailable},
}

// The caller loses access after the first check, while the database, the list of
// branches or the comparison answers. That answer itself still succeeds.
func TestHandlerReadLosesAccess(t *testing.T) {
	db, cfg := newDatabase(t)
	setup := newAPI(t, db)
	_, id, diff := setup.open(pullsPath, "key-1")
	setup.open(pullsPath, "key-2")
	list, pull := pullsPath+"?limit=1", pullsPath+"/"+id
	comments, version := commentsOf(diff)
	comments += "?limit=1"
	for _, key := range []string{"key-3", "key-4"} {
		setup.want(setup.comment("mgt_alice", key, id, version, "Why?"), http.StatusCreated)
	}

	setup.want(setup.refresh("mgt_alice", "key-5", id, version), http.StatusCreated)
	versions := pull + "/versions?limit=1"

	for name, tt := range lostAccess {
		for route, path := range map[string]string{"list": list, "pull": pull, "comments": comments, "versions": versions} {
			t.Run(name+"/"+route+" during query", func(t *testing.T) {
				var a *api
				queried := false
				traced := cfg.Copy()
				traced.Tracer = queryHook(func(sql string) {
					if strings.Contains(sql, "FROM margit_collaboration.pull_requests p") || strings.Contains(sql, "FROM margit_collaboration.pull_request_comments") {
						a.mu.Lock()
						defer a.mu.Unlock()
						queried = true
						tt.change(a)
					}
				})
				a = newAPI(t, connect(t, traced))
				a.want(a.request("mgt_bob", path, ""), tt.status)
				if !queried {
					t.Error("the request made no query")
				}
				if a.link != "" {
					t.Errorf("Link %q in a refusal", a.link)
				}
			})
		}
		t.Run(name+"/pull during list of branches", func(t *testing.T) {
			a := newAPI(t, db)
			a.afterRefs = func() { tt.change(a) }
			a.want(a.request("mgt_bob", pull, ""), tt.status)
			if a.calls["refs"] != 1 || a.calls["compare"] != 0 {
				t.Errorf("calls %v, want 1 list of branches and no comparison", a.calls)
			}
		})
		t.Run(name+"/pull during comparison", func(t *testing.T) {
			a := newAPI(t, db)
			a.addBranches("a")
			a.afterCompare = func() { tt.change(a) }
			a.want(a.request("mgt_bob", pull, ""), tt.status)
			if a.calls["compare"] != 1 {
				t.Errorf("%d comparisons, want 1", a.calls["compare"])
			}
		})
	}
}

// The caller loses access while the database returns what a POST or its retry
// created or closed, or why it can't be closed. The response withholds it, and a
// retry with access returns it.
func TestHandlerPostLosesAccess(t *testing.T) {
	db, cfg := newDatabase(t)
	setup := newAPI(t, db)
	_, id, diff := setup.open(pullsPath, "setup")
	_, version := commentsOf(diff)
	open := func(a *api, key string) *http.Request {
		r := a.request("mgt_alice", pullsPath, openBody)
		r.Header.Set("Idempotency-Key", key)
		return r
	}
	comment := func(a *api, key string) *http.Request {
		return a.comment("mgt_alice", key, id, version, "Why?")
	}

	// Each key closes a pull request of its own, which the first call opens.
	closing := func(a *api, key string) *http.Request {
		_, id, diff := setup.open(pullsPath, key+"/setup")
		_, version := commentsOf(diff)
		return a.close("mgt_alice", key, id, version)
	}

	// Each key edits a pull request of its own, as in closing.
	editing := func(tok string, revision int) func(a *api, key string) *http.Request {
		return func(a *api, key string) *http.Request {
			_, id, _ := setup.open(pullsPath, key+"/setup")
			return a.edit(tok, key, id, "Why", revision)
		}
	}

	for name, tt := range lostAccess {
		for route, post := range map[string]struct {
			request func(a *api, key string) *http.Request
			before  func(a *api, key string)
		}{
			"edit":                  {editing("mgt_alice", 1), nil},
			"edit retry":            {editing("mgt_alice", 1), func(_ *api, key string) { setup.want(editing("mgt_alice", 1)(setup, key), http.StatusOK) }},
			"conflict, description": {editing("mgt_alice", 2), nil},
			"open":                  {open, nil},
			"open retry":            {open, func(_ *api, key string) { setup.want(open(setup, key), http.StatusCreated) }},
			"comment":               {comment, nil},
			"comment retry":         {comment, func(_ *api, key string) { setup.want(comment(setup, key), http.StatusCreated) }},
			"close":                 {closing, nil},
			"close retry":           {closing, func(_ *api, key string) { setup.want(closing(setup, key), http.StatusOK) }},
			"conflict, closed": {closing, func(_ *api, key string) {
				first := closing(setup, key)
				first.Header.Set("Idempotency-Key", key+"/first")
				setup.want(first, http.StatusOK)
			}},
			"conflict, stale": {closing, func(_ *api, key string) {
				_, id, _ := setup.open(pullsPath, key+"/setup")
				addVersion(t, db, id)
			}},

			// Another attempt commits after the first lookup, and the branch is gone.
			"open concurrent retry": {open, func(a *api, key string) {
				a.answers["compare"] = func(w http.ResponseWriter, r *http.Request) {
					setup.want(open(setup, key), http.StatusCreated)
					refuse(http.StatusNotFound, "")(w, r)
				}
			}},
		} {
			t.Run(name+"/"+route, func(t *testing.T) {
				var a *api
				queried := false
				traced := cfg.Copy()
				traced.Tracer = queryHook(func(sql string) {
					// Only the queries that read the record back match, and they come after
					// the last check of write access. The insert of a comment also reads the
					// comments, to find the parent, but starts with WITH.
					if strings.HasPrefix(strings.TrimSpace(sql), "SELECT") &&
						(strings.Contains(sql, "FROM margit_collaboration.pull_requests p") || strings.Contains(sql, "FROM margit_collaboration.pull_request_comments")) {
						a.mu.Lock()
						defer a.mu.Unlock()
						queried = true
						tt.change(a)
					}
				})
				a = newAPI(t, connect(t, traced))
				key := t.Name()
				if post.before != nil {
					post.before(a, key)
				}
				a.want(post.request(a, key), tt.status)
				if !queried {
					t.Error("the request didn't read the record back")
				}

				if strings.HasPrefix(route, "conflict") {
					setup.want(post.request(setup, key), http.StatusConflict)
					return
				}

				// The record was committed before the refusal.
				var recorded string
				if err := db.QueryRowContext(t.Context(), `
SELECT coalesce(comment_id, pull_request_id) FROM margit_collaboration.idempotency_keys
WHERE idempotency_key = $1`, key).Scan(&recorded); err != nil {
					t.Fatal(err)
				}
				success := http.StatusCreated
				if strings.HasPrefix(route, "close") || strings.HasPrefix(route, "edit") {
					success = http.StatusOK
				}
				if got := setup.want(post.request(setup, key), success); got["id"] != recorded {
					t.Errorf("retry with access: got ID %v, want %s", got["id"], recorded)
				}
			})
		}
	}
}

// The database is nil, so a request that got past its checks would panic.
func TestHandlerRefusesPage(t *testing.T) {
	a := newAPI(t, nil)
	for query, status := range map[string]int{
		"limit=": http.StatusUnprocessableEntity, "limit": http.StatusUnprocessableEntity,
		"limit=0": http.StatusUnprocessableEntity, "limit=101": http.StatusUnprocessableEntity, "limit=x": http.StatusUnprocessableEntity,
		"limit=10&limit=101": http.StatusUnprocessableEntity, "limit=101&limit=10": http.StatusUnprocessableEntity,
		"cursor=x": http.StatusUnprocessableEntity, "limit=1;cursor=x": http.StatusBadRequest,
	} {
		for _, path := range []string{pullsPath, noComments, refreshPath} {
			a.want(a.request("mgt_alice", path+"?"+query, ""), status)
		}
	}
	if len(a.calls) != 0 {
		t.Errorf("storage was called: %v", a.calls)
	}
}

func TestHandlerDiff(t *testing.T) {
	db, _ := newDatabase(t)
	a := newAPI(t, db)
	_, id, diff := a.open(pullsPath, "key-1")
	_, otherID, _ := a.open(pullsPath, "key-2")

	source, target := a.branches["refs/heads/topic"], a.branches["refs/heads/main"]
	comparison := func(mergeBase string) map[string]any {
		return map[string]any{
			"base_oid": target, "head_oid": source, "merge_base": mergeBase,
			"ahead_by": 1.0, "behind_by": 1.0, "commits": []any{}, "truncated": true,
			"files": []any{map[string]any{
				"path": "caf\uFFFD", "path_raw": "Y2Fm6Q==", "old_path": "", "old_path_raw": "",
				"status": "added", "additions": 1.0, "deletions": 0.0,
			}},
		}
	}
	answer := func(v map[string]any) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if q := r.URL.Query(); q.Get("base") != target || q.Get("head") != source {
				t.Errorf("compared %s, want the recorded commits", r.URL.RawQuery)
			}
			reply(w, http.StatusOK, v)
		}
	}

	want := comparison(strings.Repeat("3", 40))
	a.answers["compare"] = answer(want)
	for _, tok := range []string{"mgt_bob", "mgt_ci"} {
		if got := a.want(a.request(tok, diff, ""), http.StatusOK); !reflect.DeepEqual(got, want) {
			t.Errorf("as %s: got %v, want %v", tok, got, want)
		}
	}

	otherTips := comparison(strings.Repeat("3", 40))
	otherTips["head_oid"] = strings.Repeat("4", 40)
	missingCommit := comparison(strings.Repeat("3", 40))
	missingCommit["truncated"] = false
	noLists := map[string]any{"base_oid": target, "head_oid": source, "merge_base": strings.Repeat("3", 40)}
	for name, tt := range map[string]struct {
		answer http.HandlerFunc
		status int
	}{
		"other merge base": {answer(comparison(strings.Repeat("4", 40))), http.StatusServiceUnavailable},
		"other tips":       {answer(otherTips), http.StatusServiceUnavailable},
		"no lists":         {answer(noLists), http.StatusServiceUnavailable},
		"missing commit":   {answer(missingCommit), http.StatusServiceUnavailable},
		"missing commits":  {refuse(http.StatusNotFound, ""), http.StatusUnprocessableEntity},
		"refused":          {refuse(http.StatusUnprocessableEntity, ""), http.StatusUnprocessableEntity},
		"lost access":      {refuse(http.StatusForbidden, ""), http.StatusForbidden},
		"busy":             {refuse(http.StatusTooManyRequests, ""), http.StatusTooManyRequests},
		"fails":            {refuse(http.StatusInternalServerError, ""), http.StatusServiceUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			a.answers["compare"] = tt.answer
			a.want(a.request("mgt_bob", diff, ""), tt.status)
		})
	}

	before := a.calls["compare"]
	for _, path := range []string{
		strings.Replace(diff, "/app/", "/other/", 1),
		strings.Replace(diff, id, otherID, 1),
		pullsPath + "/" + id + "/versions/" + id + "/diff",
	} {
		a.want(a.request("mgt_bob", path, ""), http.StatusNotFound)
	}
	if a.calls["compare"] != before {
		t.Error("a version that doesn't belong to the path was compared")
	}
}

func TestHandlerDiffPatch(t *testing.T) {
	db, _ := newDatabase(t)
	a := newAPI(t, db)
	_, _, diff := a.open(pullsPath, "key-1")
	source, target := a.branches["refs/heads/topic"], a.branches["refs/heads/main"]
	mergeBase := strings.Repeat("3", 40)
	a.branches["refs/heads/topic"] = strings.Repeat("4", 40)

	get := func(accept string) *http.Request {
		r := a.request("mgt_bob", diff, "")
		r.Header.Set("Accept", accept)
		return r
	}
	answer := func(patch string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if q := r.URL.Query(); q.Get("base") != mergeBase || q.Get("head") != source || r.Header.Get("Accept") != "text/plain" {
				t.Errorf("compared %s as %q, want a patch from the recorded merge base to the source", r.URL.RawQuery, r.Header.Get("Accept"))
			}
			sendPatch(w, patch, mergeBase, source)
		}
	}

	// A patch holds the files' bytes, which need not be UTF-8.
	const patch = "diff --git a/x b/x\n+caf\xe9\n"
	a.answers["compare"] = answer(patch)
	w := httptest.NewRecorder()
	a.handler.ServeHTTP(w, get(" Text/PLAIN\t"))
	if ct := w.Header().Get("Content-Type"); w.Code != http.StatusOK || ct != "text/plain; charset=utf-8" || w.Body.String() != patch {
		t.Errorf("got status %d, %q and %q, want the patch", w.Code, ct, w.Body.String())
	}

	// A patch over either limit is an error in JSON, never part of the patch.
	a.answers["compare"] = answer(strings.Repeat("x", client.PreviewLimit+1))
	a.want(get("text/plain"), http.StatusUnprocessableEntity)
	a.answers["compare"] = refuse(http.StatusUnprocessableEntity, "")
	a.want(get("text/plain"), http.StatusUnprocessableEntity)
	a.answers["compare"] = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte(patch))
	}
	a.want(get("text/plain"), http.StatusServiceUnavailable)
	for name, header := range unconfirmedPatches {
		t.Run(name, func(t *testing.T) {
			a.answers["compare"] = sendUnconfirmed(header)
			a.want(get("text/plain"), http.StatusServiceUnavailable)
		})
	}

	a.answers["compare"] = func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Accept"); got != "application/json" {
			t.Errorf("asked storage for %q, want JSON", got)
		}
		if got := r.URL.Query().Get("base"); got != target {
			t.Errorf("compared from %s, want the recorded target", got)
		}
		reply(w, http.StatusOK, map[string]any{
			"base_oid": target, "head_oid": source, "merge_base": mergeBase,
			"ahead_by": 1, "behind_by": 1, "commits": []any{map[string]any{"oid": source}}, "files": []any{}, "truncated": false,
		})
	}
	for _, accept := range []string{"", "*/*", "text/plainx", "text/plain;q=1", "text/plain; charset=utf-8", "text/plain, application/json", "text/plain, text/plain"} {
		a.want(get(accept), http.StatusOK)
	}
	two := get("text/plain")
	two.Header.Add("Accept", "text/plain")
	a.want(two, http.StatusOK)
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
			requests := make([]*http.Request, 0, 6+len(readPaths))
			requests = append(requests, a.request("mgt_alice", pullsPath, openBody),
				a.request("mgt_alice", commentPath, commentJSON), a.request("mgt_alice", closePath, closeJSON),
				a.request("mgt_alice", refreshPath, closeJSON), a.request("mgt_alice", intentPath, ""),
				a.request("mgt_alice", checkedIntentPath, ""))
			for _, path := range readPaths {
				requests = append(requests, a.request("mgt_alice", path, ""))
			}
			for _, r := range requests {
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
		a.want(a.request(tok, commentPath, commentJSON), http.StatusForbidden)
		a.want(a.request(tok, closePath, closeJSON), http.StatusForbidden)
		a.want(a.request(tok, refreshPath, closeJSON), http.StatusForbidden)
		a.want(a.request(tok, intentPath, ""), http.StatusForbidden)
		a.want(a.request(tok, checkedIntentPath, ""), http.StatusForbidden)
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

func TestHandlerRefusesComment(t *testing.T) {
	a := newAPI(t, nil)
	with := func(field string) string { return strings.Replace(commentJSON, "{", "{"+field+",", 1) }
	text := func(s string) string { return strings.Replace(commentJSON, "Why?", s, 1) }
	key := func(values ...string) http.Header { return http.Header{"Idempotency-Key": values} }
	for name, tt := range map[string]struct {
		body   string
		header http.Header
		status int
	}{
		"no key":            {commentJSON, key(), http.StatusBadRequest},
		"two keys":          {commentJSON, key("a", "b"), http.StatusBadRequest},
		"key with space":    {commentJSON, key("a b"), http.StatusUnprocessableEntity},
		"text":              {commentJSON, http.Header{"Content-Type": {"text/plain"}}, http.StatusUnsupportedMediaType},
		"null":              {"null", nil, http.StatusBadRequest},
		"two objects":       {commentJSON + "{}", nil, http.StatusBadRequest},
		"repeated field":    {with(`"body":"x"`), nil, http.StatusBadRequest},
		"author":            {with(`"author":"x"`), nil, http.StatusBadRequest},
		"reply":             {with(`"reply_to":"x"`), nil, http.StatusBadRequest},
		"line":              {with(`"line":1`), nil, http.StatusBadRequest},
		"not UTF-8":         {text("caf\xe9"), nil, http.StatusBadRequest},
		"lone surrogate":    {text(`\ud800`), nil, http.StatusBadRequest},
		"large body":        {text(strings.Repeat("x", 16<<10)), nil, http.StatusRequestEntityTooLarge},
		"empty text":        {text(""), nil, http.StatusUnprocessableEntity},
		"NUL":               {text(`a\u0000b`), nil, http.StatusUnprocessableEntity},
		"no fields":         {"{}", nil, http.StatusUnprocessableEntity},
		"malformed version": {strings.Replace(commentJSON, repo, "x", 1), nil, http.StatusUnprocessableEntity},
		"number as version": {`{"version_id":123,"body":"x"}`, nil, http.StatusBadRequest},
		"null as version":   {`{"version_id":null,"body":"x"}`, nil, http.StatusUnprocessableEntity},
		"malformed parent":  {with(`"parent_id":"x"`), nil, http.StatusUnprocessableEntity},
		"empty parent":      {with(`"parent_id":""`), nil, http.StatusUnprocessableEntity},
		"number as parent":  {with(`"parent_id":123`), nil, http.StatusBadRequest},
		"two parents":       {with(`"parent_id":null,"parent_id":"` + repo + `"`), nil, http.StatusBadRequest},
		"number as text":    {`{"version_id":"` + repo + `","body":123}`, nil, http.StatusBadRequest},
		"null as text":      {`{"version_id":"` + repo + `","body":null}`, nil, http.StatusUnprocessableEntity},
	} {
		t.Run(name, func(t *testing.T) {
			r := a.request("mgt_alice", commentPath, tt.body)
			maps.Copy(r.Header, tt.header)
			a.want(r, tt.status)
		})
	}
	if len(a.calls) != 0 {
		t.Errorf("storage was called: %v", a.calls)
	}

	// A body of exactly 16 KiB passes. mgt_bob can't write, so the request got
	// past the checks of its input.
	longest := text(strings.Repeat("x", 16<<10-len(text(""))))
	a.want(a.request("mgt_bob", commentPath, longest), http.StatusForbidden)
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
			a.want(a.request("mgt_alice", commentPath, commentJSON), tt.status)
			a.want(a.request("mgt_alice", closePath, closeJSON), tt.status)
			a.want(a.request("mgt_alice", refreshPath, closeJSON), tt.status)
			a.want(a.request("mgt_alice", intentPath, ""), tt.status)
			a.want(a.request("mgt_alice", checkedIntentPath, ""), tt.status)
			if tt.step != "active" {
				for _, path := range readPaths {
					a.want(a.request("mgt_alice", path, ""), tt.status)
				}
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
	for _, path := range readPaths {
		a.want(a.request("mgt_bob", path, ""), http.StatusServiceUnavailable)
	}

	// newAPI checks that the log holds neither the text nor the key.
	comment := a.request("mgt_alice", commentPath, strings.Replace(commentJSON, "Why?", "sentinel text", 1))
	comment.Header.Set("Idempotency-Key", "sentinel-key")
	a.want(comment, http.StatusServiceUnavailable)
	a.want(a.request("mgt_alice", closePath, closeJSON), http.StatusServiceUnavailable)
	a.want(a.request("mgt_alice", refreshPath, closeJSON), http.StatusServiceUnavailable)
	if a.calls["compare"] != 0 {
		t.Error("a comparison was made without an answer from the database")
	}
	for _, route := range []string{
		"POST /-/forge/v1/repos/{org}/{repo}/pulls",
		"GET /-/forge/v1/repos/{org}/{repo}/pulls/{id}",
		"POST /-/forge/v1/repos/{org}/{repo}/pulls/{id}/comments",
		"POST /-/forge/v1/repos/{org}/{repo}/pulls/{id}/close",
		"POST /-/forge/v1/repos/{org}/{repo}/pulls/{id}/versions",
		"GET /-/forge/v1/repos/{org}/{repo}/pulls/{id}/versions",
		"GET /-/forge/v1/repos/{org}/{repo}/pulls/{id}/versions/{version}/comments",
	} {
		if !strings.Contains(a.log.String(), `"route":"`+route+`"`) {
			t.Errorf("no route %q in the log:\n%s", route, a.log.String())
		}
	}
}

// Without access to idempotency_keys only POST fails, as the upgrade notes say.
// The test renames the table, because revoking a grant needs a second role,
// which the test server's role may not be allowed to create.
func TestHandlerWithoutKeyTable(t *testing.T) {
	db, _ := newDatabase(t)
	a := newAPI(t, db)
	_, id, diff := a.open(pullsPath, "key-1")
	exec(t, db, `ALTER TABLE margit_collaboration.idempotency_keys RENAME TO hidden`)

	for _, key := range []string{"key-1", "key-2"} {
		r := a.request("mgt_alice", pullsPath, openBody)
		r.Header.Set("Idempotency-Key", key)
		a.want(r, http.StatusServiceUnavailable)
	}
	wantRows(t, db, 1)

	// A diff compares the recorded commits by OID.
	for _, oid := range []string{strings.Repeat("1", 40), strings.Repeat("2", 40)} {
		a.branches[oid] = oid
	}
	for _, path := range []string{pullsPath, pullsPath + "/" + id, diff} {
		a.want(a.request("mgt_bob", path, ""), http.StatusOK)
	}
}

func TestHandlerPaths(t *testing.T) {
	a := newAPI(t, nil)
	for _, path := range []string{
		pullsPath + "/", intentPath + "/", checkedIntentPath + "/", refreshPath + "/", refreshPath + "/" + repo, noDiff + "/", "/-/forge/v1/", "/-/forge/v1/repos/acme//pulls/" + repo,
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
	a.want(a.request("mgt_alice", pullsPath+"/"+repo+"/versions/not-a-ulid/diff", ""), http.StatusNotFound)
	if want := map[string]int{"caller": 4, "repo": 3}; !maps.Equal(a.calls, want) {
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

func TestHandlerProjection(t *testing.T) {
	db, _ := newDatabase(t)
	if err := collabdb.BootstrapProjection(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	exec(t, db, `SELECT margit_projection.operate('enroll',$1,NULL,NULL,'01JF0000000000000000000002',false)`, repo)
	a := newAPI(t, db)
	a.want(a.request("mgt_alice", pullsPath, ""), http.StatusServiceUnavailable)
	_, c := newStorage(t)
	if _, _, err := pulls.ReadList(t.Context(), db, c.WithToken("mgt_bob"), pulls.PageRequest{Org: "acme", Repo: "app"}); !errors.Is(err, collabdb.ErrUnavailable) {
		t.Fatalf("browser list: %v", err)
	}
	a.want(a.request("mgt_alice", pullsPath, openBody), http.StatusServiceUnavailable)
	wantRows(t, db, 0)
}
