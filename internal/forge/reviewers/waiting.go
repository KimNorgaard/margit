package reviewers

import (
	"context"
	"database/sql"
	"time"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
	"github.com/KimNorgaard/margit/pkg/client"
)

// WaitingPull is an open pull request that waits for one of its reviewers.
type WaitingPull struct {
	RepositoryID, ID, Title string

	CreatedAt   time.Time
	Unavailable bool // Only RepositoryID is set, for the later access check.
}

// Waiting returns the pull requests that wait for the caller, oldest first and at most
// limit. Those are the open ones that the caller is assigned to and whose current
// version they haven't commented on. See docs/adr/0120-pull-requests-waiting.md.
//
// storage acts as the caller. Waiting doesn't check that they may read the
// repositories, so the caller of this function has to, after it returns. A caller
// without an account gets nothing. The errors are those of Search.
func Waiting(ctx context.Context, db *sql.DB, storage *client.Client, limit int) (prs []WaitingPull, err error) {
	caller, err := storage.VerifiedCaller(ctx)
	if err != nil {
		return nil, searchStorageError("caller", err)
	}
	if caller.Kind != "human" || caller.AccountId == nil {
		return nil, nil
	}
	err = collabdb.Read(ctx, db, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, selectWaiting, *caller.AccountId, limit)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		var ids []string
		for rows.Next() {
			var pr WaitingPull
			if err := rows.Scan(&pr.RepositoryID, &pr.ID, &pr.Title, &pr.CreatedAt); err != nil {
				return err
			}
			prs = append(prs, pr)
			ids = append(ids, pr.RepositoryID)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		available, err := collabdb.AvailableRepositories(ctx, tx, ids)
		if err != nil {
			return err
		}
		for i, id := range ids {
			if !available[id] {
				prs[i] = WaitingPull{RepositoryID: id, Unavailable: true}
			}
		}
		return nil
	})
	if err != nil {
		return nil, searchDatabaseError(err)
	}
	return prs, nil
}

// ponytail: selectWaiting reads all of reviewer_assignments, whose key starts with the
// repository. An index on account_id is a migration, so it waits for a deployment that
// needs it.
const selectWaiting = `
SELECT p.repository_id, p.id, p.title, p.created_at
FROM margit_collaboration.reviewer_assignments a
JOIN margit_collaboration.pull_requests p ON p.repository_id = a.repository_id AND p.id = a.pull_request_id
WHERE a.account_id = $1 AND p.state = 'open' AND NOT EXISTS (
	SELECT FROM margit_collaboration.pull_request_comments c
	WHERE c.repository_id = p.repository_id AND c.pull_request_id = p.id
		AND c.version_id = p.current_version_id AND c.author_account_id = a.account_id
)
ORDER BY p.created_at, p.repository_id, p.id
LIMIT $2`
