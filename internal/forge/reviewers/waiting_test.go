package reviewers_test

import (
	"context"
	"database/sql"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/internal/forge/reviewers"
)

func TestWaiting(t *testing.T) {
	db, _ := newDatabase(t)
	s := newSelfAPI(t, db)
	bobs := s.client.WithToken("mgt_bob")
	want := func(when string, limit int, ids ...string) {
		t.Helper()
		prs, err := reviewers.Waiting(t.Context(), db, bobs, limit)
		got := make([]string, 0, len(prs))
		for _, pr := range prs {
			got = append(got, pr.ID)
			if pr.RepositoryID != repo || pr.Title != "Add search" || pr.CreatedAt.IsZero() {
				t.Errorf("%s: got %+v", when, pr)
			}
		}
		if err != nil || !slices.Equal(got, ids) {
			t.Errorf("%s: got %q, %v, want %q", when, got, err, ids)
		}
	}
	assign := func(account, handle, pullID string) {
		exec(t, db, `INSERT INTO margit_collaboration.profiles (account_id, handle) VALUES ($1, $2) ON CONFLICT DO NOTHING`, account, handle)
		exec(t, db, `
INSERT INTO margit_collaboration.reviewer_assignments (repository_id, pull_request_id, account_id, assigner_account_id, assigner_subject)
VALUES ($1, $2, $3, $4, $5)`, repo, pullID, account, alice, []byte(issuer+"alice"))
	}

	open := func(key string) pulls.PullRequest {
		pr, err := pulls.Open(t.Context(), db, openRequest(alice, key))
		if err != nil {
			t.Fatal(err)
		}
		return pr
	}
	first, second, others := open("1"), open("2"), open("3")
	want("unassigned", 10)
	assign(bob, "bob", first.ID)
	assign(bob, "bob", second.ID)
	assign(person(1), "p1", others.ID)
	want("two assigned", 10, first.ID, second.ID)
	want("limit", 1, first.ID)

	// The order is that of opening, and not of the IDs.
	exec(t, db, `UPDATE margit_collaboration.pull_requests SET created_at = now() - interval '1 day' WHERE id = $1`, second.ID)
	want("second is older", 10, second.ID, first.ID)

	version := pulls.VersionRef{RepositoryID: repo, PullRequestID: first.ID, VersionID: first.Version.ID}
	comment := func(account string) {
		t.Helper()
		_, err := pulls.AddComment(t.Context(), db, pulls.CommentRequest{
			Version: version, Author: pulls.Actor{AccountID: account, Subject: issuer + "x"}, IdempotencyKey: "comment", Body: "Looks good.",
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	comment(alice)
	want("comment by somebody else", 10, second.ID, first.ID)
	comment(bob)
	want("comment by the reviewer", 10, second.ID)
	_, err := pulls.Refresh(t.Context(), db, pulls.RefreshRequest{
		Version: version, Author: pulls.Actor{AccountID: alice, Subject: issuer + "x"}, IdempotencyKey: "refresh",
		SourceOID: strings.Repeat("4", 40), TargetOID: strings.Repeat("2", 40), MergeBaseOID: strings.Repeat("3", 40),
	})
	if err != nil {
		t.Fatal(err)
	}
	want("new version", 10, second.ID, first.ID)

	for _, state := range []string{"closed", "merging", "merged"} {
		exec(t, db, `UPDATE margit_collaboration.pull_requests SET state = $2 WHERE id = $1`, second.ID, state)
		want(state, 10, first.ID)
	}
	exec(t, db, `DELETE FROM margit_collaboration.reviewer_assignments WHERE account_id = $1`, bob)
	want("assignment removed", 10)
}

func TestWaitingRefused(t *testing.T) {
	db, _ := newDatabase(t)
	s := newSelfAPI(t, db)

	// Without an account there is no use of the database.
	for _, tok := range []string{"mgt_unbound", "mgt_ci"} {
		if prs, err := reviewers.Waiting(t.Context(), nil, s.client.WithToken(tok), 1); len(prs) != 0 || err != nil {
			t.Errorf("%s: got %v, %v, want nothing", tok, prs, err)
		}
	}
	_, err := reviewers.Waiting(t.Context(), nil, s.client.WithToken("mgt_unknown"), 1)
	if e, ok := err.(interface{ HTTPStatus() int }); !ok || e.HTTPStatus() != http.StatusUnauthorized {
		t.Errorf("refused token: got %v, want status 401", err)
	}

	// The request of a client that gave up can still use the map.
	answers := func(answer http.HandlerFunc) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.answers["caller"] = answer
	}
	for name, answer := range map[string]http.HandlerFunc{
		"broken": searchRefuse(http.StatusInternalServerError, ""),
		"slow":   func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() },
	} {
		answers(answer)
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		_, err := reviewers.Waiting(ctx, nil, s.client.WithToken("mgt_bob"), 1)
		cancel()
		if err == nil || strings.Contains(err.Error(), "mgt_") {
			t.Errorf("%s caller route: got %v, want an error without the token", name, err)
		}
	}
	answers(nil)

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := reviewers.Waiting(canceled, db, s.client.WithToken("mgt_bob"), 1); err == nil {
		t.Error("canceled: no error")
	}
	closed, err := sql.Open("pgx", "postgres://zz_user@127.0.0.1:1/zz_db")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = closed.Close() }()
	if _, err := reviewers.Waiting(t.Context(), closed, s.client.WithToken("mgt_bob"), 1); err == nil || strings.Contains(err.Error(), "zz_") {
		t.Errorf("no database: got %v, want an error without its address", err)
	}
}

func TestWaitingUnavailable(t *testing.T) {
	db, _ := newDatabase(t)
	newAssigned(t, db)
	s := newSelfAPI(t, db)
	ctx := t.Context()
	if err := collabdb.BootstrapProjection(ctx, db); err != nil {
		t.Fatal(err)
	}
	exec(t, db, `SELECT margit_projection.operate('enroll',$1,NULL,NULL,'01JF0000000000000000000002',false)`, repo)
	got, err := reviewers.Waiting(ctx, db, s.client.WithToken("mgt_bob"), 10)
	if err != nil || !slices.Equal(got, []reviewers.WaitingPull{{RepositoryID: repo, Unavailable: true}}) {
		t.Fatalf("waiting: %+v, %v", got, err)
	}
}
