package reviewers_test

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/KimNorgaard/margit/internal/forge/reviewers"
	"github.com/KimNorgaard/margit/pkg/client"
)

// formPost returns a form of acme/app whose token and write access are good.
func formPost(key string) reviewers.ListingPost {
	return reviewers.ListingPost{
		Org: "acme", Repo: "app", IdempotencyKey: key,
		Confirm:     func(string, string) error { return nil },
		WriteAccess: func(context.Context) (string, error) { return repo, nil },
	}
}

type postFunc func(context.Context, *sql.DB, *client.Client, reviewers.ListingPost) error

var postFuncs = map[string]postFunc{"list": reviewers.PostListing, "withdraw": reviewers.PostWithdrawal}

func TestPostListing(t *testing.T) {
	db, _ := newDatabase(t)
	a := newSelfAPI(t, db)
	post := func(f postFunc, tok, key string) {
		t.Helper()
		p := formPost(key)
		confirmed := false
		p.Confirm = func(accountID, repositoryID string) error {
			confirmed = accountID == bob && repositoryID == repo
			return nil
		}
		if err := f(t.Context(), db, a.client.WithToken(tok), p); err != nil || !confirmed {
			t.Fatalf("%s: %v, confirmed %v", key, err, confirmed)
		}
	}
	post(reviewers.PostListing, "mgt_bob", "list")
	wantCounts(t, db, "listed", 1, 1)
	a.wantReviewers("", "", "bob")

	// A retry with another login changes nothing, and neither does one after the
	// withdrawal.
	post(reviewers.PostListing, "mgt_bob2", "list")
	wantKeySubject(t, db, request("list"), issuer+"bob\x00\\000")
	post(reviewers.PostWithdrawal, "mgt_bob", "withdraw")
	post(reviewers.PostListing, "mgt_bob", "list")
	wantCounts(t, db, "withdrawn", 0, 2)

	post(reviewers.PostListing, "mgt_bob", "again")
	post(reviewers.PostWithdrawal, "mgt_bob", "withdraw")
	wantCounts(t, db, "retried withdrawal", 1, 3)

	// A key belongs to one operation of either the forms or the API.
	want := func(what string, err error) {
		t.Helper()
		if e, ok := errors.AsType[interface {
			error
			HTTPStatus() int
		}](err); !ok || e.HTTPStatus() != http.StatusConflict {
			t.Errorf("%s: got %v, want a 409", what, err)
		}
	}
	want("withdraw with the key of list", reviewers.PostWithdrawal(t.Context(), db, a.client.WithToken("mgt_bob"), formPost("again")))
	if _, err := reviewers.AddListing(t.Context(), db, csrfKey, request("again")); !errors.Is(err, reviewers.ErrConflict) {
		t.Errorf("API with the key of a form: %v", err)
	}
	mustAdd(t, db, request("api"))
	want("form with the key of the API", reviewers.PostListing(t.Context(), db, a.client.WithToken("mgt_bob"), formPost("api")))
	wantCounts(t, db, "conflicts", 1, 4)
}

// Each refusal comes before the database is used, which a nil one shows.
func TestPostListingRefused(t *testing.T) {
	stale := errors.New("stale form")
	denied := sessionAnswer(t, http.StatusForbidden, `{"message":"sentinel","code":"write_denied","request_id":"r"}`)
	for name, tt := range map[string]struct {
		tok    string
		change func(*reviewers.ListingPost)
		is     error
		status int // 0 for an error without a status
	}{
		"confirm": {tok: "mgt_bob", is: stale, change: func(p *reviewers.ListingPost) {
			p.Confirm = func(string, string) error { return stale }
			p.WriteAccess = func(context.Context) (string, error) { t.Error("write access checked first"); return repo, nil }
		}},
		"unknown token":      {tok: "mgt_none", status: 401},
		"no account":         {tok: "mgt_unbound", status: 403},
		"service account":    {tok: "mgt_ci", status: 403},
		"unknown repository": {tok: "mgt_bob", status: 404, change: func(p *reviewers.ListingPost) { p.Repo = "none" }},
		"malformed key":      {tok: "mgt_bob", status: 422, change: func(p *reviewers.ListingPost) { p.IdempotencyKey = "" }},
		"write denied":       {tok: "mgt_bob", status: 403, change: func(p *reviewers.ListingPost) { p.WriteAccess = denied }},
		"repository gone": {tok: "mgt_bob", status: 404, change: func(p *reviewers.ListingPost) {
			p.WriteAccess = sessionAnswer(t, http.StatusNotFound, `{"message":"repository not found","request_id":"r"}`)
		}},
		"storage busy":    {tok: "mgt_bob", status: 429, change: func(p *reviewers.ListingPost) { p.WriteAccess = sessionAnswer(t, 429, `{}`) }},
		"session refused": {tok: "mgt_bob", status: 401, change: func(p *reviewers.ListingPost) { p.WriteAccess = sessionAnswer(t, 401, `{}`) }},
		"forge secret":    {tok: "mgt_bob", change: func(p *reviewers.ListingPost) { p.WriteAccess = sessionAnswer(t, 403, `{"message":"sentinel"}`) }},
		"older storage":   {tok: "mgt_bob", change: func(p *reviewers.ListingPost) { p.WriteAccess = sessionAnswer(t, 404, `{}`) }},
		"outage":          {tok: "mgt_bob", change: func(p *reviewers.ListingPost) { p.WriteAccess = sessionAnswer(t, 500, `{"message":"sentinel"}`) }},
		"two repositories": {tok: "mgt_bob", change: func(p *reviewers.ListingPost) {
			p.WriteAccess = func(context.Context) (string, error) { return otherRepo, nil }
		}},
	} {
		for operation, post := range postFuncs {
			t.Run(name+"/"+operation, func(t *testing.T) {
				a := newSelfAPI(t, nil)
				p := formPost("key")
				if tt.change != nil {
					tt.change(&p)
				}
				err := post(t.Context(), nil, a.client.WithToken(tt.tok), p)
				status := 0
				if e, ok := errors.AsType[interface {
					error
					HTTPStatus() int
				}](err); ok {
					status = e.HTTPStatus()
				}
				if err == nil || status != tt.status || tt.is != nil && !errors.Is(err, tt.is) {
					t.Fatalf("got %v with status %d, want %d", err, status, tt.status)
				}
				if strings.Contains(err.Error(), "sentinel") || strings.Contains(err.Error(), bob) {
					t.Errorf("the error quotes storage: %v", err)
				}
			})
		}
	}
}

func TestPostListingWithoutProfile(t *testing.T) {
	db, _ := newDatabase(t)
	a := newSelfAPI(t, db)
	err := reviewers.PostListing(t.Context(), db, a.client.WithToken("mgt_alice"), formPost("key"))
	if e, ok := errors.AsType[interface {
		error
		HTTPStatus() int
	}](err); !ok || e.HTTPStatus() != http.StatusUnprocessableEntity {
		t.Errorf("got %v, want a 422", err)
	}
	wantCounts(t, db, "no profile", 0, 0)
}

// sessionAnswer returns the write access check of a client whose storage answers
// with status and body.
func sessionAnswer(t *testing.T, status int, body string) func(context.Context) (string, error) {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	sessions := client.NewSessions(srv.URL, strings.Repeat("A", 43), srv.Client())
	return func(ctx context.Context) (string, error) {
		return sessions.WriteAccess(ctx, repo, strings.Repeat("A", 43), "acme", "app")
	}
}
