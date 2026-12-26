package reviewers

import (
	"context"
	"database/sql"
	"errors"

	"github.com/KimNorgaard/margit/pkg/client"
)

// PageRequest is a request of a signed-in visitor for a page of the web UI that
// lists reviewers. All its strings come from the visitor's request.
type PageRequest struct {
	Org, Repo, PullRequestID string

	// Search selects the people who are listed in the repository and whose handles
	// start with Prefix. Without it, the page has the reviewers assigned to the
	// pull request.
	Search bool
	Prefix string

	// Cursor is what ReadSessionPage returned for the previous page of the same list, and
	// "" for the first one.
	Cursor string

	// Identify gets the IDs of the visitor's account and of the repository from
	// storage's answers, once the visitor may write. The forms of the page need
	// them, and no page may show them.
	Identify func(accountID, repositoryID string)

	// WriteAccess and ActiveAccounts are those methods of client.Sessions for the
	// visitor's session and the repository. Only a search uses ActiveAccounts, and
	// only the assigned reviewers use WriteAccess.
	WriteAccess    func(ctx context.Context) (repositoryID string, err error)
	ActiveAccounts func(ctx context.Context, credential string, accountIDs []string) (repositoryID string, active []string, err error)
}

// ReadSessionPage is Search and Assigned for the web UI, with their errors and the API's
// default limit, except that a repository that the visitor can't read has status
// 404. storage acts as the signed-in visitor with a token that only reads.
// credential is the forge's secret for p.ActiveAccounts.
//
// A search also needs a pull request of the repository, because its page belongs
// to one.
func ReadSessionPage(ctx context.Context, db *sql.DB, storage *client.Client, credential string, p PageRequest) (handles []string, next string, err error) {
	find := SearchRequest{Org: p.Org, Repo: p.Repo, Prefix: p.Prefix, Cursor: p.Cursor, Limit: defaultSearchLimit}
	if err := find.check(); err != nil {
		return nil, "", err
	}
	check := sessionWrite(p.WriteAccess)
	if p.Search {
		check = sessionActive(credential, p.ActiveAccounts)
	}
	s, err := begin(ctx, storage, check, p.Org, p.Repo)
	if errors.Is(err, errUnreadable) {
		return nil, "", errNoRepository
	}
	if err != nil {
		return nil, "", err
	}

	p.Identify(s.callerID, s.repositoryID)

	assigned := AssignedRequest{Org: p.Org, Repo: p.Repo, PullRequestID: p.PullRequestID, Cursor: p.Cursor, Limit: defaultSearchLimit}
	if !p.Search {
		return s.assigned(ctx, db, assigned)
	}
	if _, err := readAssigned(ctx, db, s.repositoryID, assigned); err != nil {
		return nil, "", s.outcome(ctx, err)
	}
	return s.find(ctx, db, find)
}
