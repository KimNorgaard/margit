package reviewers

import (
	"context"
	"database/sql"
	"errors"
	"net/http"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
	"github.com/KimNorgaard/margit/pkg/client"
)

// AssignedRequest names the pull request whose reviewers to list. All of it
// comes from the caller's request.
type AssignedRequest struct {
	Org, Repo, PullRequestID string

	// Cursor is what Assigned returned for the previous page, and "" for the
	// first one.
	Cursor string

	Limit int // 1 to 100
}

// Assigned returns the handles, in byte order, of the reviewers assigned to an
// open or closed pull request. next is the cursor of the next page, and "" on
// the last one. An assignment outlasts the reviewer's listing, account and
// access, and the result says nothing about any of them.
//
// storage acts as the caller, who must be a person with an account and write
// access, both before the lookup and after it. credential is the forge's secret
// for client.ActiveAccounts. The errors are those of Search, with a refusal
// with status 404 if the repository has no such pull request.
func Assigned(ctx context.Context, db *sql.DB, storage *client.Client, credential string, r AssignedRequest) (handles []string, next string, err error) {
	if err := checkPage(r.Cursor, r.Limit); err != nil {
		return nil, "", err
	}
	s, err := begin(ctx, storage, tokenCheck(storage, credential, r.Org, r.Repo), r.Org, r.Repo)
	if err != nil {
		return nil, "", err
	}
	return s.assigned(ctx, db, r)
}

// assigned is Assigned for a valid r and a caller whose access begin has checked.
func (s search) assigned(ctx context.Context, db *sql.DB, r AssignedRequest) (handles []string, next string, err error) {
	handles, err = readAssigned(ctx, db, s.repositoryID, r)
	missing := errors.Is(err, ErrNotFound)
	if err != nil && !missing {
		return nil, "", searchDatabaseError(err)
	}

	// The caller can lose access during the lookup, and a 404 tells them about
	// the pull request too.
	if _, err := s.active(ctx, nil); err != nil {
		return nil, "", err
	}
	if missing {
		return nil, "", &searchRefusal{http.StatusNotFound, "pull request not found"}
	}
	if len(handles) > r.Limit {
		return handles[:r.Limit], handles[r.Limit-1], nil
	}
	return handles, "", nil
}

// readAssigned returns the handles after r.Cursor, and one more than r.Limit if
// there is another page. It returns ErrNotFound if the repository has no pull
// request with the ID.
func readAssigned(ctx context.Context, db *sql.DB, repositoryID string, r AssignedRequest) (handles []string, err error) {
	if !searchULID.MatchString(r.PullRequestID) {
		return nil, ErrNotFound
	}
	err = collabdb.ReadRepository(ctx, db, repositoryID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, selectAssigned, repositoryID, r.PullRequestID, r.Cursor, r.Limit+1)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		found := false
		for rows.Next() {
			found = true
			var handle sql.NullString
			if err := rows.Scan(&handle); err != nil {
				return err
			}
			if handle.Valid {
				handles = append(handles, handle.String)
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if !found {
			return ErrNotFound
		}
		return nil
	})
	return handles, err
}

// selectAssigned returns one row with a null if the pull request exists and no
// handle follows $3, and no row if it doesn't exist. Handles compare byte by
// byte, as in selectListed.
const selectAssigned = `
SELECT f.handle
FROM margit_collaboration.pull_requests p
LEFT JOIN (
	margit_collaboration.reviewer_assignments a
	JOIN margit_collaboration.profiles f ON f.account_id = a.account_id
) ON a.repository_id = p.repository_id AND a.pull_request_id = p.id AND f.handle > $3
WHERE p.repository_id = $1 AND p.id = $2
ORDER BY f.handle
LIMIT $4`
