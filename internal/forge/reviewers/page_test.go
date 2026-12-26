package reviewers_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/internal/forge/reviewers"
	"github.com/KimNorgaard/margit/pkg/client"
)

// sessionCheck asks storage about a session, with IDs on the active accounts
// route and with nil on the write access route.
type sessionCheck func(ctx context.Context, ids []string) (repositoryID string, active []string, err error)

// page reads a page of acme/app as tok. check answers for the session. If it is
// nil, the active accounts route for tokens stands in for both routes. A page
// that uses the wrong route fails the test.
func (s *searchStorage) page(t *testing.T, tok string, p reviewers.PageRequest, check sessionCheck) ([]string, string, error) {
	t.Helper()
	p.Org, p.Repo = "acme", "app"
	if check == nil {
		check = func(ctx context.Context, ids []string) (string, []string, error) {
			got, err := s.client.WithToken(tok).ActiveAccounts(ctx, "acme", "app", searchSecret, ids)
			if err != nil {
				return "", nil, err
			}
			return got.RepositoryId, got.AccountIds, nil
		}
	}
	p.Identify = func(accountID, repositoryID string) {
		if accountID != alice || repositoryID != repo {
			t.Errorf("identified as %s in %s", accountID, repositoryID)
		}
	}
	p.WriteAccess = func(ctx context.Context) (string, error) {
		if p.Search {
			t.Error("a search used the write access route")
		}
		id, _, err := check(ctx, nil)
		return id, err
	}
	p.ActiveAccounts = func(ctx context.Context, credential string, ids []string) (string, []string, error) {
		if !p.Search || credential != searchSecret {
			t.Errorf("active accounts request with search %v and the credential %q", p.Search, credential)
		}
		if ids == nil {
			ids = []string{}
		}
		return check(ctx, ids)
	}
	return reviewers.ReadSessionPage(t.Context(), s.db, s.client.WithToken(tok), searchSecret, p)
}

// bothRoutes is the check of a session whose storage answers both routes with
// status and body.
func bothRoutes(t *testing.T, status int, body string) sessionCheck {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	secret := strings.Repeat("A", 43)
	sessions := client.NewSessions(srv.URL, secret, srv.Client())
	return func(ctx context.Context, ids []string) (string, []string, error) {
		if ids == nil {
			id, err := sessions.WriteAccess(ctx, repo, secret, "acme", "app")
			return id, nil, err
		}
		got, err := sessions.ActiveAccounts(ctx, client.SessionActiveQuery{
			ID: repo, Digest: secret, Org: "acme", Repo: "app", Credential: secret, AccountIDs: ids,
		})
		if err != nil {
			return "", nil, err
		}
		return got.RepositoryId, got.AccountIds, nil
	}
}

func wantStatus(t *testing.T, handles []string, next string, err error, status int) {
	t.Helper()
	got := 0
	if e, ok := errors.AsType[interface {
		error
		HTTPStatus() int
	}](err); ok {
		got = e.HTTPStatus()
	}
	if err == nil || got != status || handles != nil || next != "" {
		t.Fatalf("got %q, %q, %v with status %d, want only an error with %d", handles, next, err, got, status)
	}
	for _, private := range []string{"sentinel", "zz_", alice, searchSecret} {
		if strings.Contains(err.Error(), private) {
			t.Errorf("%q in the error %q", private, err)
		}
	}
}

func TestReadSessionPage(t *testing.T) {
	db, _ := newDatabase(t)
	s := newSearchStorage(t, db)
	pr, other := openPull(t, db, "open"), openPull(t, db, "other")
	assigned, listed := make([]string, 0, 31), make([]string, 0, 31)
	for i := range 31 {
		assigned = append(assigned, fmt.Sprintf("a%02d", i))
		assignPerson(t, db, i, pr, assigned[i])
		listed = append(listed, fmt.Sprintf("p%02d", i))
		addPerson(t, db, 100+i, repo, listed[i])
	}
	addPerson(t, db, 200, repo, "zoe")
	addPerson(t, db, 201, repo, "p_suspended")
	s.suspended[person(201)] = true
	assignPerson(t, db, 0, other, "a00")

	for _, tt := range []struct {
		p    reviewers.PageRequest
		want []string
	}{
		{reviewers.PageRequest{PullRequestID: pr}, assigned},
		{reviewers.PageRequest{PullRequestID: other}, assigned[:1]},
		{reviewers.PageRequest{PullRequestID: pr, Search: true, Prefix: "p"}, listed},
		{reviewers.PageRequest{PullRequestID: pr, Search: true}, append(slices.Clone(listed), "zoe")},
		{reviewers.PageRequest{PullRequestID: pr, Search: true, Prefix: "a"}, nil},
	} {
		var got []string
		for pages := 0; ; pages++ {
			handles, next, err := s.page(t, "mgt_alice", tt.p, nil)
			if err != nil || pages > 2 || next != "" && len(handles) != 30 {
				t.Fatalf("%+v: got %q, %q, %v", tt.p, handles, next, err)
			}
			got = append(got, handles...)
			if next == "" {
				break
			}
			tt.p.Cursor = next
		}
		if !slices.Equal(got, tt.want) {
			t.Errorf("search %v for %q: got %q, want %q", tt.p.Search, tt.p.Prefix, got, tt.want)
		}
	}

	// A pull request of no or another repository has no page, not even for a
	// search. Storage confirms write access before either answer.
	open := openRequest(alice, "foreign")
	open.RepositoryID = otherRepo
	foreign, err := pulls.Open(t.Context(), db, open)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{missingPull, foreign.ID, "x", ""} {
		for _, search := range []bool{false, true} {
			p := reviewers.PageRequest{PullRequestID: id, Search: search}
			s.batches = nil
			handles, next, err := s.page(t, "mgt_alice", p, nil)
			wantStatus(t, handles, next, err, http.StatusNotFound)
			if !slices.Equal(s.batches, []int{0, 0}) {
				t.Errorf("%q: checks of %v IDs, want two without any", id, s.batches)
			}

			// Access that ends during the lookup hides whether it exists.
			handles, next, err = s.page(t, "mgt_alice", p, deniedLater(t))
			wantStatus(t, handles, next, err, http.StatusForbidden)
		}
	}

	// Access that ends before the answer hides the handles that were found.
	for _, p := range []reviewers.PageRequest{{PullRequestID: pr}, {PullRequestID: pr, Search: true}} {
		handles, next, err := s.page(t, "mgt_alice", p, deniedLater(t))
		wantStatus(t, handles, next, err, http.StatusForbidden)
	}
	_ = db.Close()
	for _, search := range []bool{false, true} {
		handles, next, err := s.page(t, "mgt_alice", reviewers.PageRequest{PullRequestID: pr, Search: search}, nil)
		wantStatus(t, handles, next, err, 0)
	}
}

// deniedLater is the check of a session that loses write access after the first
// request.
func deniedLater(t *testing.T) sessionCheck {
	t.Helper()
	denied, calls := bothRoutes(t, http.StatusForbidden, `{"message":"sentinel","code":"write_denied","request_id":"r"}`), 0
	return func(ctx context.Context, ids []string) (string, []string, error) {
		if calls++; calls > 1 {
			return denied(ctx, ids)
		}
		return repo, ids, nil
	}
}

// Storage can check write access while it can't read account states. Every
// search then fails alike, or the difference would show who is suspended. The
// assigned reviewers don't depend on account states.
func TestSearchWithoutAccountStates(t *testing.T) {
	db, _ := newDatabase(t)
	s := newSearchStorage(t, db)
	pr := openPull(t, db, "open")
	addPerson(t, db, 0, repo, "suspended")
	s.suspended[person(0)] = true
	addPerson(t, db, 1, repo, "expired")
	exec(t, db, `UPDATE margit_collaboration.reviewer_listings SET expires_at = now() - interval '1 hour' WHERE account_id = $1`, person(1))
	addPerson(t, db, 2, repo, "active")
	assignPerson(t, db, 3, pr, "assigned")

	down := bothRoutes(t, http.StatusServiceUnavailable, `{"message":"sentinel","request_id":"r"}`)
	session := func(ctx context.Context, ids []string) (string, []string, error) {
		if len(ids) > 0 {
			return down(ctx, ids)
		}
		return repo, nil, nil
	}

	// bob has a profile and isn't listed.
	var token, page string
	for i, prefix := range []string{"suspended", "expired", "bob", "nobody", "active", ""} {
		// Without an outage, only an active match shows.
		var want []string
		if prefix == "active" || prefix == "" {
			want = []string{"active"}
		}
		s.wantPage(t, searchFor(prefix, "", 30), want, "")

		s.onActive = func(ids []string) {
			if len(ids) > 0 {
				s.answers["active"] = searchRefuse(http.StatusInternalServerError, "")
			}
		}
		handles, next, err := s.search(t.Context(), "mgt_alice", searchFor(prefix, "", 30))
		wantStatus(t, handles, next, err, 0)
		s.onActive, s.answers = nil, map[string]http.HandlerFunc{}

		handles, next, pageErr := s.page(t, "mgt_alice", reviewers.PageRequest{PullRequestID: pr, Search: true, Prefix: prefix}, session)
		wantStatus(t, handles, next, pageErr, 0)
		if i == 0 {
			token, page = err.Error(), pageErr.Error()
		}
		if err.Error() != token || pageErr.Error() != page {
			t.Errorf("%q: got %q and %q, want %q and %q", prefix, err, pageErr, token, page)
		}
	}

	handles, _, err := s.page(t, "mgt_alice", reviewers.PageRequest{PullRequestID: pr}, session)
	if err != nil || !slices.Equal(handles, []string{"assigned"}) {
		t.Errorf("assigned reviewers: got %q, %v", handles, err)
	}
}

// Each refusal comes before the database is used, which a nil one shows.
func TestReadSessionPageRefused(t *testing.T) {
	answer := func(status int, body string) sessionCheck { return bothRoutes(t, status, body) }
	for name, tt := range map[string]struct {
		tok    string
		check  sessionCheck
		status int // 0 for an error without a status
	}{
		"unknown token":   {"mgt_none", nil, 401},
		"no account":      {"mgt_unbound", nil, 403},
		"service account": {"mgt_ci", nil, 403},
		"write denied":    {"mgt_reader", answer(403, `{"message":"sentinel","code":"write_denied","request_id":"r"}`), 403},
		"session refused": {"mgt_alice", answer(401, `{}`), 401},
		"repository gone": {"mgt_alice", answer(404, `{"message":"repository not found","request_id":"r"}`), 404},
		"storage busy":    {"mgt_alice", answer(429, `{}`), 429},
		"older storage":   {"mgt_alice", answer(404, `{}`), 0},
		"session secret":  {"mgt_alice", answer(403, `{"message":"sentinel"}`), 0},
		"reviewer secret": {"mgt_alice", answer(403, `{"message":"sentinel","code":"invalid_reviewer_client","request_id":"r"}`), 0},
		"outage":          {"mgt_alice", answer(500, `{"message":"sentinel"}`), 0},
		"two repositories": {"mgt_alice", func(context.Context, []string) (string, []string, error) {
			return otherRepo, nil, nil
		}, 0},
	} {
		for _, search := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/search %v", name, search), func(t *testing.T) {
				s := newSearchStorage(t, nil)
				handles, next, err := s.page(t, tt.tok, reviewers.PageRequest{PullRequestID: missingPull, Search: search}, tt.check)
				wantStatus(t, handles, next, err, tt.status)
			})
		}
	}

	// A visitor who can't read the repository gets the answer for a missing one.
	for _, status := range []int{http.StatusForbidden, http.StatusNotFound} {
		for _, search := range []bool{false, true} {
			s := newSearchStorage(t, nil)
			s.answers["repo"] = searchRefuse(status, "")
			handles, next, err := s.page(t, "mgt_alice", reviewers.PageRequest{PullRequestID: missingPull, Search: search}, nil)
			wantStatus(t, handles, next, err, http.StatusNotFound)
			if err.Error() != "repository not found" {
				t.Errorf("status %d from storage: got %q", status, err)
			}
		}
	}

	// Malformed input doesn't reach storage.
	s := newSearchStorage(t, nil)
	for _, p := range []reviewers.PageRequest{{Cursor: "zz_\x00"}, {Search: true, Cursor: "Zz_"}, {Search: true, Prefix: "zz_%"}, {Search: true, Prefix: strings.Repeat("z", 65)}} {
		handles, next, err := s.page(t, "mgt_alice", p, func(context.Context, []string) (string, []string, error) {
			t.Error("storage was asked")
			return repo, nil, nil
		})
		wantStatus(t, handles, next, err, http.StatusUnprocessableEntity)
	}
}
