package webui

import (
	"context"
	"errors"
	"net/http"
	"net/url"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

// These errors hold nothing of the search, because it says whom the visitor
// looked for.
var (
	errReviewersDenied = errors.New("webui: no write access for the reviewers of a pull request")
	errHandlePrefix    = errors.New("webui: malformed reviewer search")
)

// ReviewerQuery is what a reviewers page asks. Its strings come from the visitor.
type ReviewerQuery struct {
	Org, Repo, PullRequestID string

	// Search selects the listed people whose handles start with Prefix. Without it,
	// the page has the assigned reviewers.
	Search bool
	Prefix string

	Cursor string

	// Identify gets the IDs of the visitor's account and of the repository, as
	// storage names them, before the page is returned.
	Identify func(accountID, repositoryID string)

	// WriteAccess is that of CommentPost. The assigned reviewers use it, and a
	// search uses ActiveAccounts.
	WriteAccess func(ctx context.Context) (repositoryID string, err error)

	// ActiveAccounts asks storage which accounts are active, if the visitor may
	// write, and returns the ID of the repository it checked. credential is the
	// forge's reviewer secret. Its errors are those of
	// client.Sessions.ActiveAccounts.
	ActiveAccounts func(ctx context.Context, credential string, accountIDs []string) (repositoryID string, active []string, err error)
}

// reviewerPage is the list of a reviewers page.
type reviewerPage struct {
	// URL is the page of the assigned reviewers, and Pull that of the pull request.
	URL, Pull string

	Search bool
	Prefix string

	// Forms has a form for each person in the list. In a search they assign, and
	// otherwise they remove.
	Forms []reviewerForm
}

// reviewersURL returns the reviewers page of a pull request.
func reviewersURL(repo *storageapiv1.Repository, id string) string {
	return pullURL(repo, id) + "/reviewers"
}

// readReviewerQuery reads the query string of a reviewers page into the fields of
// ReviewerQuery that it holds. A repeated q or cursor is refused, as in
// pullCursor.
func readReviewerQuery(query string) (ReviewerQuery, error) {
	q, err := url.ParseQuery(query)
	if err != nil || len(q["q"]) > 1 || len(q[cursorParam]) > 1 {
		return ReviewerQuery{}, errNotFound
	}
	return ReviewerQuery{Search: q.Has("q"), Prefix: q.Get("q"), Cursor: q.Get(cursorParam)}, nil
}

// reviewers shows the reviewers assigned to a pull request, or with q the listed
// people whom a search finds. Only a writer may see either.
func (h *handler) reviewers(ctx context.Context, r *http.Request) (*view, error) {
	if !h.signedIn {
		return nil, errSignIn
	}
	q, err := readReviewerQuery(r.URL.RawQuery)
	if err != nil {
		return nil, err
	}
	s, err := h.session(r)
	if err != nil {
		return nil, err
	}

	repo := &storageapiv1.Repository{Org: r.PathValue("org"), Name: r.PathValue("repo")}
	q.Org, q.Repo, q.PullRequestID = repo.Org, repo.Name, r.PathValue("id")
	q.WriteAccess = func(ctx context.Context) (string, error) {
		return h.auth.Sessions.WriteAccess(ctx, s.id, s.digest, repo.Org, repo.Name)
	}
	q.ActiveAccounts = h.activeAccounts(s, repo.Org, repo.Name)
	use := formUse{pullRequestID: q.PullRequestID}
	q.Identify = func(accountID, repositoryID string) { use.accountID, use.repositoryID = accountID, repositoryID }
	handles, next, err := h.auth.ReadReviewers(ctx, h.client, q)
	switch code := statusCode(err); {
	case code == http.StatusForbidden:
		return nil, errReviewersDenied
	case code == http.StatusUnprocessableEntity && q.Search && q.Cursor == "":
		return nil, errHandlePrefix
	case err != nil:
		return nil, pullError(err)
	}

	page := &reviewerPage{
		URL: reviewersURL(repo, q.PullRequestID), Pull: pullURL(repo, q.PullRequestID),
		Search: q.Search, Prefix: q.Prefix, Forms: make([]reviewerForm, len(handles)),
	}
	action := actionRemove
	if q.Search {
		action = actionAssign
	}
	for i, handle := range handles {
		use.action = reviewerAction(action, handle)
		page.Forms[i] = newReviewerForm(page.URL, action, handle, newRetryHandle(use, ""))
	}
	v := &view{Template: "reviewers", Title: "Reviewers · " + repo.Org + "/" + repo.Name, Org: repo.Org, Repo: repo.Name, Reviewers: page}
	first := page.URL
	if q.Search {
		first += "?" + url.Values{"q": {q.Prefix}}.Encode()
	}
	v.page(first, q.Cursor, next)
	return v, nil
}

// activeAccounts returns the function ActiveAccounts of ReviewerQuery for a
// session.
func (h *handler) activeAccounts(s *session, org, repo string) func(context.Context, string, []string) (string, []string, error) {
	return func(ctx context.Context, credential string, accountIDs []string) (string, []string, error) {
		got, err := h.auth.Sessions.ActiveAccounts(ctx, client.SessionActiveQuery{
			ID: s.id, Digest: s.digest, Org: org, Repo: repo, Credential: credential, AccountIDs: accountIDs,
		})
		if err != nil {
			return "", nil, err
		}
		return got.RepositoryId, got.AccountIds, nil
	}
}
