package reviewers_test

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
	"github.com/KimNorgaard/margit/internal/forge/reviewers"
	"github.com/KimNorgaard/margit/pkg/client"
)

var searchSecret = strings.Repeat("s", 43)

// searchStorage answers the three Storage API routes that Search uses, for the
// public repositories acme/app and acme/other. A test changes its fields only
// between searches or in onActive.
type searchStorage struct {
	t      *testing.T
	db     *sql.DB
	client *client.Client // without a token
	mu     sync.Mutex

	callers   map[string]map[string]any // by token
	writers   map[string]bool           // by token
	repos     map[string]string         // IDs by name
	suspended map[string]bool           // by account ID

	// answers replace the answer to a step: caller, repo or active.
	answers map[string]http.HandlerFunc

	// onActive runs before the answer to each active accounts request.
	onActive func(ids []string)
	batches  []int // sizes of the active accounts requests
}

func newSearchStorage(t *testing.T, db *sql.DB) *searchStorage {
	t.Helper()
	human := map[string]any{"kind": "human", "subject": issuer + "alice", "account_id": alice}
	s := &searchStorage{
		t: t, db: db,
		callers: map[string]map[string]any{
			"mgt_alice":   human,
			"mgt_reader":  human,
			"mgt_unbound": {"kind": "human", "subject": issuer + "new", "account_id": nil},
			"mgt_ci":      {"kind": "service", "subject": "serviceaccount:ci", "account_id": nil},
		},
		writers:   map[string]bool{"mgt_alice": true, "mgt_unbound": true, "mgt_ci": true},
		repos:     map[string]string{"app": repo, "other": otherRepo},
		suspended: map[string]bool{},
		answers:   map[string]http.HandlerFunc{},
	}
	srv := httptest.NewTLSServer(s)
	t.Cleanup(srv.Close)
	s.client = client.New(srv.URL, nil, srv.Client())
	return s
}

func searchReply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.MarshalWrite(w, v)
}

// searchRefuse answers with an error that quotes the credentials.
func searchRefuse(status int, code string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		e := map[string]string{"message": "sentinel " + r.Header.Get("Authorization") + searchSecret, "request_id": repo}
		if code != "" {
			e["code"] = code
		}
		searchReply(w, status, e)
	}
}

func (s *searchStorage) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	name, route, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/-/api/v1/repos/acme/"), "/")
	step := map[string]string{"": "repo", "active-accounts": "active"}[route]
	if r.URL.Path == "/-/api/v1/caller" {
		step = "caller"
	}
	var in struct {
		AccountIDs []string `json:"account_ids"`
	}
	if step == "active" {
		if err := json.UnmarshalRead(r.Body, &in); err != nil || in.AccountIDs == nil || len(in.AccountIDs) > 100 {
			s.t.Errorf("active accounts got %d IDs, %v", len(in.AccountIDs), err)
		}
		if r.Header.Get("Margit-Reviewer-Client") != searchSecret {
			s.t.Error("active accounts got a wrong reviewer secret")
		}
		s.batches = append(s.batches, len(in.AccountIDs))
		if s.onActive != nil {
			s.onActive(in.AccountIDs)
		}
	}

	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	id := s.repos[name]
	switch answer := s.answers[step]; {
	case answer != nil:
		answer(w, r)
	case s.callers[tok] == nil:
		searchRefuse(http.StatusUnauthorized, "")(w, r)
	case step == "caller":
		searchReply(w, http.StatusOK, s.callers[tok])
	case id == "":
		searchRefuse(http.StatusNotFound, "")(w, r)
	case step == "repo":
		searchReply(w, http.StatusOK, map[string]string{"id": id, "org": "acme", "name": name, "visibility": "public", "default_branch": "refs/heads/main"})
	case !s.writers[tok]:
		searchRefuse(http.StatusForbidden, "")(w, r)
	default:
		active := slices.DeleteFunc(in.AccountIDs, func(id string) bool { return s.suspended[id] })
		searchReply(w, http.StatusOK, map[string]any{"repository_id": id, "account_ids": active})
	}
}

func (s *searchStorage) search(ctx context.Context, tok string, r reviewers.SearchRequest) ([]string, string, error) {
	return reviewers.Search(ctx, s.db, s.client.WithToken(tok), searchSecret, r)
}

// searchFor searches acme/app as a writer.
func searchFor(prefix, cursor string, limit int) reviewers.SearchRequest {
	return reviewers.SearchRequest{Org: "acme", Repo: "app", Prefix: prefix, Cursor: cursor, Limit: limit}
}

func (s *searchStorage) wantPage(t *testing.T, r reviewers.SearchRequest, handles []string, next string) {
	t.Helper()
	got, gotNext, err := s.search(t.Context(), "mgt_alice", r)
	if err != nil {
		t.Fatalf("Search %+v: %v", r, err)
	}
	if !slices.Equal(got, handles) || gotNext != next {
		t.Errorf("Search %+v: got %q and the cursor %q, want %q and %q", r, got, gotNext, handles, next)
	}
}

// wantError checks that a search returns nothing but an error with the
// status, which is 0 for one that isn't a refusal, and that it leaks nothing.
func (s *searchStorage) wantError(t *testing.T, tok string, r reviewers.SearchRequest, status int) {
	t.Helper()
	handles, next, err := s.search(t.Context(), tok, r)
	if err == nil || handles != nil || next != "" {
		t.Fatalf("Search %+v as %s: got %q, %q, %v, want only an error", r, tok, handles, next, err)
	}
	got := 0
	if refusal, ok := errors.AsType[interface {
		error
		HTTPStatus() int
	}](err); ok {
		got = refusal.HTTPStatus()
	}
	if got != status {
		t.Errorf("Search %+v as %s: status %d (%v), want %d", r, tok, got, err, status)
	}
	for _, secret := range []string{"sentinel", "mgt_", searchSecret, alice, bob, issuer, "zz_private"} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("Search %+v as %s: %q in the error %q", r, tok, secret, err)
		}
	}
}

// person returns the account ID of the nth person that addPerson made.
func person(n int) string { return fmt.Sprintf("01JG%022d", n) }

// addPerson creates a profile and lists it in the repository.
func addPerson(t *testing.T, db *sql.DB, n int, repositoryID, handle string) {
	t.Helper()
	exec(t, db, `INSERT INTO margit_collaboration.profiles (account_id, handle) VALUES ($1, $2)`, person(n), handle)
	mustAdd(t, db, consented(csrfKey, reviewers.Request{
		RepositoryID: repositoryID, AccountID: person(n), Subject: issuer + handle, IdempotencyKey: "list",
	}))
}

func TestSearchPrefix(t *testing.T) {
	db, _ := newDatabase(t)
	s := newSearchStorage(t, db)
	const defaultHandle = "user-abcdefghijklmnop"
	for i, handle := range []string{"ann_b", "annxb", "ann", "ann2", "carl", defaultHandle, "ann_away"} {
		addPerson(t, db, i, repo, handle)
	}
	addPerson(t, db, 7, otherRepo, "ann_elsewhere")
	s.suspended[person(6)] = true // ann_away

	// bob has a profile and isn't listed.
	s.wantPage(t, searchFor("", "", 100), []string{"ann", "ann2", "ann_b", "annxb", "carl", defaultHandle}, "")
	for prefix, want := range map[string][]string{
		"ann":          {"ann", "ann2", "ann_b", "annxb"},
		"ann_":         {"ann_b"},
		"_":            nil,
		"nn":           nil,
		"user-":        {defaultHandle},
		"bob":          nil,
		"ann_away":     nil,
		"ann_else":     nil,
		"carl":         {"carl"},
		"carla":        nil,
		"-":            nil,
		"zz_private":   nil,
		"user-abcdefg": {defaultHandle},
	} {
		s.wantPage(t, searchFor(prefix, "", 30), want, "")
	}

	other := searchFor("ann", "", 30)
	other.Repo = "other"
	s.wantPage(t, other, []string{"ann_elsewhere"}, "")
}

func TestSearchConsent(t *testing.T) {
	db, _ := newDatabase(t)
	s := newSearchStorage(t, db)
	s.wantPage(t, searchFor("bob", "", 30), nil, "")
	mustAdd(t, db, request("list-1"))
	s.wantPage(t, searchFor("bob", "", 30), []string{"bob"}, "")

	// The expired row is still there.
	age(t, db)
	s.wantPage(t, searchFor("bob", "", 30), nil, "")
	wantCounts(t, db, "expired", 1, 1)
	mustAdd(t, db, request("list-2"))
	s.wantPage(t, searchFor("bob", "", 30), []string{"bob"}, "")
	mustWithdraw(t, db, request("withdraw"))
	s.wantPage(t, searchFor("bob", "", 30), nil, "")
}

// 250 people are listed, and whole batches of them are suspended.
func TestSearchPagesPastSuspended(t *testing.T) {
	db, _ := newDatabase(t)
	s := newSearchStorage(t, db)
	handle := func(n int) string { return fmt.Sprintf("p%03d", n) }
	for n := range 250 {
		addPerson(t, db, n, repo, handle(n))
		s.suspended[person(n)] = true
	}
	activate := func(ns ...int) (handles []string) {
		for _, n := range ns {
			delete(s.suspended, person(n))
			handles = append(handles, handle(n))
		}
		return handles
	}
	wantBatches := func(want ...int) {
		t.Helper()
		if !slices.Equal(s.batches, want) {
			t.Errorf("active accounts requests of %v IDs, want %v", s.batches, want)
		}
		s.batches = nil
	}

	s.wantPage(t, searchFor("p", "", 2), nil, "")
	wantBatches(0, 100, 100, 50)

	// Two batches pass before the first match, and the last one has no more. A
	// full page with only suspended people after it is the last.
	all := activate(210, 249)
	s.wantPage(t, searchFor("p", "", 2), all, "")
	wantBatches(0, 100, 100, 50)
	s.wantPage(t, searchFor("p", "", 1), all[:1], all[0])
	wantBatches(0, 100, 100, 50)
	s.wantPage(t, searchFor("p", all[0], 1), all[1:], "")
	wantBatches(0, 39)

	// Matches at both ends of a batch. The search stops at the first one that
	// doesn't fit.
	all = append(activate(0, 99, 100, 199, 200), all...)
	s.wantPage(t, searchFor("p", "", 1), all[:1], all[0])
	wantBatches(0, 100)
	for limit := 1; limit <= len(all)+1; limit++ {
		var got []string
		for cursor, pages := "", 0; ; pages++ {
			page, next, err := s.search(t.Context(), "mgt_alice", searchFor("p", cursor, limit))
			if err != nil || len(page) > limit || next != "" && (len(page) != limit || next != page[limit-1]) || pages > len(all) {
				t.Fatalf("limit %d, page %d: got %q, %q, %v", limit, pages, page, next, err)
			}
			got = append(got, page...)
			if next == "" {
				break
			}
			cursor = next
		}
		if !slices.Equal(got, all) {
			t.Errorf("limit %d: got %q, want %q", limit, got, all)
		}
	}

	// A cursor stays valid when its person is suspended or withdraws.
	s.suspended[person(99)] = true
	s.wantPage(t, searchFor("p", handle(99), 1), []string{handle(100)}, handle(100))

	// Nobody is left after exactly one full batch, so the last request has only the
	// caller.
	exec(t, db, `DELETE FROM margit_collaboration.reviewer_listings WHERE account_id >= $1`, person(100))
	s.batches = nil
	s.wantPage(t, searchFor("p", "", 100), []string{handle(0)}, "")
	wantBatches(0, 100, 1)
}

func TestSearchAccess(t *testing.T) {
	db, _ := newDatabase(t)
	s := newSearchStorage(t, db)
	mustAdd(t, db, request("list-1"))
	missing := searchFor("", "", 30)
	missing.Repo = "missing"
	badName := missing
	badName.Repo = ".."

	// The repository is public, so all of these callers can read it.
	s.wantError(t, "mgt_reader", searchFor("", "", 30), http.StatusForbidden)
	s.wantError(t, "mgt_reader", searchFor("nobody", "", 30), http.StatusForbidden)
	if !slices.Equal(s.batches, []int{0, 0}) {
		t.Errorf("a reader caused requests with %v IDs, want none", s.batches)
	}
	s.wantError(t, "mgt_ci", searchFor("", "", 30), http.StatusForbidden)
	s.wantError(t, "mgt_unbound", searchFor("", "", 30), http.StatusForbidden)
	s.wantError(t, "mgt_unknown", searchFor("", "", 30), http.StatusUnauthorized)
	s.wantError(t, "mgt_alice", missing, http.StatusNotFound)
	s.wantError(t, "mgt_alice", badName, http.StatusNotFound)

	// Write access ends after the first check. Only the second request can see
	// it, also when nothing matches.
	for _, prefix := range []string{"bob", "nobody"} {
		s.batches = nil
		s.onActive = func([]string) { s.writers["mgt_alice"] = len(s.batches) < 2 }
		s.wantError(t, "mgt_alice", searchFor(prefix, "", 30), http.StatusForbidden)
		s.writers["mgt_alice"] = true
	}

	// The name leads to another repository from the first or the second check on.
	for _, n := range []int{1, 2} {
		s.batches = nil
		s.onActive = func([]string) {
			if len(s.batches) == n {
				s.repos["app"] = otherRepo
			}
		}
		s.wantError(t, "mgt_alice", searchFor("bob", "", 30), 0)
		s.repos["app"] = repo
	}
	s.onActive = nil
	s.wantPage(t, searchFor("bob", "", 30), []string{"bob"}, "")
}

func TestSearchInvalid(t *testing.T) {
	s := newSearchStorage(t, nil)
	for name, r := range map[string]reviewers.SearchRequest{
		"long prefix":     searchFor(strings.Repeat("a", 65), "", 30),
		"upper case":      searchFor("Bob", "", 30),
		"wildcard":        searchFor("b%", "", 30),
		"newline":         searchFor("bob\n", "", 30),
		"NUL":             searchFor("bob\x00", "", 30),
		"not ASCII":       searchFor("b\u00f8b", "", 30),
		"cursor":          searchFor("", "a'b", 30),
		"NUL in cursor":   searchFor("", "\x00", 30),
		"limit too small": searchFor("", "", 0),
		"limit too large": searchFor("", "", 101),
	} {
		t.Run(name, func(t *testing.T) {
			s.wantError(t, "mgt_alice", r, http.StatusUnprocessableEntity)
		})
	}
	if len(s.batches) != 0 {
		t.Errorf("%d requests reached storage", len(s.batches))
	}
}

func TestSearchStorageFails(t *testing.T) {
	db, _ := newDatabase(t)
	s := newSearchStorage(t, db)
	mustAdd(t, db, request("list-1"))
	for _, tt := range []struct {
		step   string
		answer http.HandlerFunc
		status int
	}{
		{"caller", searchRefuse(http.StatusNotFound, ""), 0},
		{"caller", searchRefuse(http.StatusInternalServerError, ""), 0},
		{"repo", searchRefuse(http.StatusInternalServerError, ""), 0},
		{"repo", searchRefuse(http.StatusTooManyRequests, ""), http.StatusTooManyRequests},
		{"repo", func(w http.ResponseWriter, _ *http.Request) { searchReply(w, 200, map[string]string{"id": "sentinel"}) }, 0},
		{"active", searchRefuse(http.StatusNotFound, ""), 0},
		{"active", searchRefuse(http.StatusInternalServerError, ""), 0},
		{"active", searchRefuse(http.StatusForbidden, client.CodeInvalidReviewerClient), 0},
		{"active", searchRefuse(http.StatusTooManyRequests, ""), http.StatusTooManyRequests},
		{"active", func(w http.ResponseWriter, _ *http.Request) { searchReply(w, 200, "sentinel") }, 0},
	} {
		s.answers = map[string]http.HandlerFunc{tt.step: tt.answer}
		s.wantError(t, "mgt_alice", searchFor("", "", 30), tt.status)
	}

	// Storage fails only once the first page has a match.
	addPerson(t, db, 0, repo, "zz_private")
	for n := range 100 {
		addPerson(t, db, n+1, repo, fmt.Sprintf("p%03d", n))
	}
	s.answers, s.batches = map[string]http.HandlerFunc{}, nil
	s.onActive = func([]string) {
		if len(s.batches) == 3 {
			s.answers["active"] = searchRefuse(http.StatusInternalServerError, "")
		}
	}
	s.wantError(t, "mgt_alice", searchFor("", "", 100), 0)
	if len(s.batches) != 3 {
		t.Errorf("%d active accounts requests, want 3", len(s.batches))
	}
}

func TestSearchDatabaseFails(t *testing.T) {
	db, _ := newDatabase(t)
	s := newSearchStorage(t, db)
	exec(t, db, `UPDATE margit_collaboration.schema_migrations SET checksum = 'x'`)
	if _, _, err := s.search(t.Context(), "mgt_alice", searchFor("", "", 30)); !errors.Is(err, collabdb.ErrIncompatible) {
		t.Errorf("got %v, want ErrIncompatible", err)
	}

	// A caller without access learns nothing about the database.
	s.wantError(t, "mgt_reader", searchFor("", "", 30), http.StatusForbidden)
	_ = db.Close()
	s.wantError(t, "mgt_alice", searchFor("", "", 30), 0)

	// The call ends while storage answers.
	ctx, cancel := context.WithCancel(t.Context())
	s.onActive = func([]string) { cancel() }
	if handles, _, err := s.search(ctx, "mgt_alice", searchFor("", "", 30)); err == nil {
		t.Errorf("a canceled search returned %q", handles)
	}
}
