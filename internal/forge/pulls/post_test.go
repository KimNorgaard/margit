package pulls_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"testing"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/pkg/client"
)

// commentPost is a comment with a session that can write to acme/app.
func commentPost(pull, version, key, text string) pulls.CommentPost {
	return pulls.CommentPost{
		Org: "acme", Repo: "app", PullRequestID: pull, VersionID: version, IdempotencyKey: key, Body: text,
		Confirm:     func(string, string) error { return nil },
		WriteAccess: func(context.Context) (string, error) { return repo, nil },
	}
}

func TestPostComment(t *testing.T) {
	db, _ := newDatabase(t)
	a := newAPI(t, db)
	_, id, diff := a.open(pullsPath, "open-1")
	_, otherID, _ := a.open(pullsPath, "open-2")
	_, version := commentsOf(diff)
	ref := pulls.VersionRef{RepositoryID: repo, PullRequestID: id, VersionID: version}
	comments := func() []pulls.Comment {
		t.Helper()
		got, _, err := pulls.ListComments(t.Context(), db, ref, "", 10)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	// The storage of the API above keeps its own answers.
	f, c := newStorage(t)
	c = c.WithToken("mgt_alice")
	post := func(p pulls.CommentPost) error { return pulls.PostComment(t.Context(), db, c, p) }

	// An error from Confirm stops everything after it and comes back as it is.
	refused := errors.New("not this form")
	p := commentPost(id, version, "key-1", "Why?")
	p.Confirm = func(accountID, repositoryID string) error {
		if accountID != alice || repositoryID != repo {
			t.Errorf("confirm got %s and %s", accountID, repositoryID)
		}
		return refused
	}
	p.WriteAccess = func(context.Context) (string, error) {
		t.Error("write access checked for a refused form")
		return repo, nil
	}
	if err := post(p); !errors.Is(err, refused) || len(comments()) != 0 {
		t.Fatalf("got %v, comments %v", err, comments())
	}

	// The reply is lost, because the repository is gone right after the commit.
	p = commentPost(id, version, "key-1", "Why?")
	p.WriteAccess = func(context.Context) (string, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.answers["repo"] = refuse(http.StatusNotFound, "")
		return repo, nil
	}
	wantNothingShown(t, false, post(p), http.StatusNotFound)
	if got := comments(); len(got) != 1 || got[0].Body != "Why?" || got[0].Author != (pulls.Actor{AccountID: alice, Subject: issuer + "alice"}) {
		t.Fatalf("got %+v, want one comment by alice", got)
	}
	delete(f.answers, "repo")

	// A retry finds it from another login too, and after a refresh.
	if _, err := pulls.Refresh(t.Context(), db, pulls.RefreshRequest{
		Version: ref, Author: pulls.Actor{AccountID: bob, Subject: issuer + "bob"}, IdempotencyKey: "refresh",
		SourceOID: fmt.Sprintf("%040d", 4), TargetOID: fmt.Sprintf("%040d", 5), MergeBaseOID: fmt.Sprintf("%040d", 6),
	}); err != nil {
		t.Fatal(err)
	}
	c = c.WithToken("mgt_alice-cli")
	if err := post(commentPost(id, version, "key-1", "Why?")); err != nil {
		t.Errorf("retry: %v", err)
	}
	wantNothingShown(t, false, post(commentPost(id, version, "key-1", "Other")), http.StatusConflict)
	wantNothingShown(t, false, post(commentPost(otherID, version, "key-1", "Why?")), http.StatusConflict)
	wantNothingShown(t, false, post(commentPost(otherID, version, "key-2", "Why?")), http.StatusNotFound)
	if got := comments(); len(got) != 1 {
		t.Errorf("got %d comments after the retries, want 1", len(got))
	}

	p = commentPost(id, version, "key-2", "Because.")
	p.ParentID = new(repo)
	wantNothingShown(t, false, post(p), http.StatusNotFound)

	// The parent must be on the same version of the same pull request.
	parent := comments()[0].ID
	p.ParentID = &parent
	refreshed, err := pulls.Get(t.Context(), db, repo, id)
	if err != nil || refreshed.Version.ID == version {
		t.Fatalf("got version %s, %v, want a new one", refreshed.Version.ID, err)
	}
	other, err := pulls.Get(t.Context(), db, repo, otherID)
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range [][2]string{{id, refreshed.Version.ID}, {otherID, other.Version.ID}} {
		foreign := commentPost(target[0], target[1], "key-2", "Because.")
		foreign.ParentID = &parent
		wantNothingShown(t, false, post(foreign), http.StatusNotFound)
	}
	if err := post(p); err != nil {
		t.Errorf("reply: %v", err)
	}
	if got := comments(); len(got) != 2 || !slices.ContainsFunc(got, func(c pulls.Comment) bool { return c.ParentID == parent && c.Body == "Because." }) {
		t.Errorf("got %+v, want a reply to %s", got, parent)
	}
}

// Nothing here reaches the database, which is nil.
func TestPostCommentRefused(t *testing.T) {
	storageError := func(status int) error { return &client.Error{StatusCode: status, Message: "sentinel"} }
	for name, tt := range map[string]struct {
		tok    string
		step   string // of storage that gets answer
		answer http.HandlerFunc
		id     string // from the write check, or "" for repo
		write  error
		change func(*pulls.CommentPost)
		status int
	}{
		"no ReadSelf":         {step: "caller", answer: refuse(http.StatusForbidden, ""), status: 403},
		"token refused":       {tok: "mgt_unknown", status: 401},
		"caller unknown":      {step: "caller", answer: refuse(http.StatusNotFound, ""), status: 503},
		"no account":          {tok: "mgt_unbound", status: 403},
		"service account":     {tok: "mgt_ci", status: 403},
		"unreadable":          {step: "repo", answer: refuse(http.StatusNotFound, ""), status: 404},
		"write denied":        {write: fmt.Errorf("%w: %w", client.ErrWriteDenied, storageError(403)), status: 403},
		"session ended":       {write: storageError(401), status: 401},
		"wrong forge secret":  {write: storageError(403), status: 503},
		"repository gone":     {write: storageError(404), status: 404},
		"older storage":       {write: client.ErrWriteAccessUnavailable, status: 503},
		"write check busy":    {write: storageError(429), status: 429},
		"write check outage":  {write: storageError(503), status: 503},
		"another repository":  {id: otherRepo, status: 503},
		"empty":               {change: func(p *pulls.CommentPost) { p.Body = "" }, status: 422},
		"NUL":                 {change: func(p *pulls.CommentPost) { p.Body = "a\x00" }, status: 422},
		"malformed version":   {change: func(p *pulls.CommentPost) { p.VersionID = "x" }, status: 422},
		"malformed parent":    {change: func(p *pulls.CommentPost) { p.ParentID = new("x") }, status: 422},
		"empty parent":        {change: func(p *pulls.CommentPost) { p.ParentID = new("") }, status: 422},
		"malformed pull":      {change: func(p *pulls.CommentPost) { p.PullRequestID = "x" }, status: 404},
		"malformed repo name": {change: func(p *pulls.CommentPost) { p.Repo = "a b" }, status: 404},
	} {
		t.Run(name, func(t *testing.T) {
			f, c := newStorage(t)
			if tt.tok == "" {
				tt.tok = "mgt_alice"
			}
			if tt.answer != nil {
				f.answers[tt.step] = tt.answer
			}
			p := commentPost(repo, repo, "key-1", "Why?")
			p.WriteAccess = func(context.Context) (string, error) {
				if tt.id != "" {
					return tt.id, nil
				}
				return repo, tt.write
			}
			if tt.change != nil {
				tt.change(&p)
			}
			wantNothingShown(t, false, pulls.PostComment(t.Context(), nil, c.WithToken(tt.tok), p), tt.status)
		})
	}
}

// closePost is a close with a session that can write to acme/app.
func closePost(pull, version, key string) pulls.ClosePost {
	p := commentPost(pull, version, key, "")
	return pulls.ClosePost{
		Org: p.Org, Repo: p.Repo, PullRequestID: pull, VersionID: version, IdempotencyKey: key,
		Confirm: p.Confirm, WriteAccess: p.WriteAccess,
	}
}

func TestPostClose(t *testing.T) {
	db, _ := newDatabase(t)
	a := newAPI(t, db)
	_, id, diff := a.open(pullsPath, "open-1")
	_, otherID, otherDiff := a.open(pullsPath, "open-2")
	_, version := commentsOf(diff)
	_, otherVersion := commentsOf(otherDiff)

	// The storage of the API above keeps its own answers.
	f, c := newStorage(t)
	c = c.WithToken("mgt_alice")
	post := func(p pulls.ClosePost) error { return pulls.PostClose(t.Context(), db, c, p) }

	// An error from Confirm stops everything after it and comes back as it is.
	refused := errors.New("not this form")
	p := closePost(id, version, "key-1")
	p.Confirm = func(accountID, repositoryID string) error {
		if accountID != alice || repositoryID != repo {
			t.Errorf("confirm got %s and %s", accountID, repositoryID)
		}
		return refused
	}
	p.WriteAccess = func(context.Context) (string, error) {
		t.Error("write access checked for a refused form")
		return repo, nil
	}
	if err := post(p); !errors.Is(err, refused) {
		t.Fatalf("got %v, want the error from Confirm", err)
	}
	wantNothingShown(t, false, post(closePost(otherID, version, "key-1")), http.StatusNotFound)
	if got := mustGet(t, db, id); got.State != "open" {
		t.Fatalf("state %s after refused requests, want open", got.State)
	}

	// The reply is lost, because the repository is gone right after the commit.
	p = closePost(id, version, "key-1")
	p.WriteAccess = func(context.Context) (string, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.answers["repo"] = refuse(http.StatusNotFound, "")
		return repo, nil
	}
	wantNothingShown(t, false, post(p), http.StatusNotFound)
	if got := mustGet(t, db, id); got.State != "closed" {
		t.Fatalf("state %s, want closed", got.State)
	}
	closer := pulls.Actor{AccountID: alice, Subject: issuer + "alice"}
	wantCloser(t, db, id, closer)

	// Without access, the closed state stays hidden too.
	wantNothingShown(t, false, post(closePost(id, version, "key-2")), http.StatusNotFound)
	delete(f.answers, "repo")

	// A retry from another login finds the close and keeps its closer.
	c = c.WithToken("mgt_alice-cli")
	if err := post(closePost(id, version, "key-1")); err != nil {
		t.Errorf("retry: %v", err)
	}
	wantCloser(t, db, id, closer)
	wantNothingShown(t, false, post(closePost(id, version, "key-2")), http.StatusConflict)
	wantNothingShown(t, false, post(closePost(otherID, otherVersion, "key-1")), http.StatusConflict)

	// A refresh by another user makes the form stale.
	if _, err := pulls.Refresh(t.Context(), db, pulls.RefreshRequest{
		Version: pulls.VersionRef{RepositoryID: repo, PullRequestID: otherID, VersionID: otherVersion},
		Author:  pulls.Actor{AccountID: bob, Subject: issuer + "bob"}, IdempotencyKey: "refresh",
		SourceOID: fmt.Sprintf("%040d", 4), TargetOID: fmt.Sprintf("%040d", 5), MergeBaseOID: fmt.Sprintf("%040d", 6),
	}); err != nil {
		t.Fatal(err)
	}
	wantNothingShown(t, false, post(closePost(otherID, otherVersion, "key-3")), http.StatusConflict)
	if got := mustGet(t, db, otherID); got.State != "open" {
		t.Errorf("state %s after a stale close, want open", got.State)
	}
}

// Nothing here reaches the database, which is nil.
func TestPostCloseRefused(t *testing.T) {
	storageError := func(status int) error { return &client.Error{StatusCode: status, Message: "sentinel"} }
	for name, tt := range map[string]struct {
		tok    string
		id     string // from the write check, or "" for repo
		write  error
		change func(*pulls.ClosePost)
		status int
	}{
		"token refused":      {tok: "mgt_unknown", status: 401},
		"service account":    {tok: "mgt_ci", status: 403},
		"write denied":       {write: fmt.Errorf("%w: %w", client.ErrWriteDenied, storageError(403)), status: 403},
		"session ended":      {write: storageError(401), status: 401},
		"wrong forge secret": {write: storageError(403), status: 503},
		"older storage":      {write: client.ErrWriteAccessUnavailable, status: 503},
		"another repository": {id: otherRepo, status: 503},
		"malformed version":  {change: func(p *pulls.ClosePost) { p.VersionID = "x" }, status: 422},
		"no key":             {change: func(p *pulls.ClosePost) { p.IdempotencyKey = "" }, status: 422},
		"malformed pull":     {change: func(p *pulls.ClosePost) { p.PullRequestID = "x" }, status: 404},
	} {
		t.Run(name, func(t *testing.T) {
			_, c := newStorage(t)
			if tt.tok == "" {
				tt.tok = "mgt_alice"
			}
			p := closePost(repo, repo, "key-1")
			p.WriteAccess = func(context.Context) (string, error) {
				if tt.id != "" {
					return tt.id, nil
				}
				return repo, tt.write
			}
			if tt.change != nil {
				tt.change(&p)
			}
			wantNothingShown(t, false, pulls.PostClose(t.Context(), nil, c.WithToken(tt.tok), p), tt.status)
		})
	}
}
