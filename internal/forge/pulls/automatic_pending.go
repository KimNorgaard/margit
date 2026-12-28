package pulls

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
)

// AutomaticCursor is a position in the list of pending automatic version requests of
// one forge client. The zero value is before the first one.
type AutomaticCursor struct{ repositoryID, pullRequestID, versionID string }

// PendingAutomaticRequest is a pending request with what its pull request and its wait
// allow now.
type PendingAutomaticRequest struct {
	// AutomaticRequest is the request as ReserveAutomaticVersion recorded it.
	AutomaticRequest

	// Current is the version that is current now, for a new report from storage. It can
	// differ from PreviousVersionID.
	Current VersionRef

	// State is the state of the pull request: open, merging, closed or merged.
	State string

	// Due says that the wait after the last claimed send has passed.
	Due bool
}

// PendingAutomaticRequests returns up to limit pending requests after the cursor that
// this forge sends as forgeClientID, from every repository. That includes a repository
// without an open pull request. They are in descending order of repository ID, pull
// request ID and version ID. It changes nothing and sends nothing to storage.
//
// The caller continues each request by its State:
//
//   - closed and merged need only EndAutomaticRequest, without evidence, even if the
//     request isn't due.
//   - merging allows nothing until the merge has ended.
//   - open can also end without evidence, if an automatic version for a later move was
//     published under the same marker. Otherwise it needs a new report from storage
//     about Current, which can end it or allow a claim. ClaimAutomaticSend refuses a
//     request that isn't Due.
//
// All of it can change after this read, and those functions check it again. Another
// client's requests are left out, because storage repeats its first answer only to the
// client that sent the request. RepositoryID says which repository a request belongs to.
// Org and Repo only find it in storage's paths, and the caller has to check there that
// they still lead to RepositoryID.
//
// next is where the following call for the same client continues. A page with fewer than
// limit requests ends the round, so next is the zero value and that call starts again. If
// the last page is full, next isn't zero, and it takes one more call, which returns no
// requests, to end the round. The cursor strictly decreases in a round, so new requests
// can't keep a round from ending, and a request that stays pending delays none after it.
// The caller has to take next even if some requests failed.
//
// After an error next is the cursor of the call, so a retry skips nothing. The limit has
// to be positive. If the schema doesn't match this build, it returns the errors of
// collabdb.Check.
//
// See docs/adr/0112-automatic-pull-request-versions.md#forge.
func PendingAutomaticRequests(ctx context.Context, db *sql.DB, forgeClientID string, after AutomaticCursor, limit int) (reqs []PendingAutomaticRequest, next AutomaticCursor, err error) {
	if limit < 1 {
		return nil, after, errors.New("pulls: the limit of pending automatic version requests isn't positive")
	}
	from := after
	if from == (AutomaticCursor{}) {
		from.repositoryID = "~" // Sorts after every ULID.
	}
	err = collabdb.Read(ctx, db, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, selectPendingAutomatic, forgeClientID, from.repositoryID, from.pullRequestID, from.versionID, limit)
		if err != nil {
			return fmt.Errorf("pulls: list pending automatic version requests: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var r PendingAutomaticRequest
			if err := rows.Scan(&r.RepositoryID, &r.PullRequestID, &r.VersionID, &r.PreviousVersionID, &r.SourceSeq,
				&r.Org, &r.Repo, &r.Marker, &r.ForgeClientID, &r.Current.VersionID, &r.State, &r.Due); err != nil {
				return fmt.Errorf("pulls: read a pending automatic version request: %w", err)
			}
			r.Current.RepositoryID, r.Current.PullRequestID = r.RepositoryID, r.PullRequestID
			reqs = append(reqs, r)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("pulls: list pending automatic version requests: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, after, err
	}
	if len(reqs) == limit {
		last := reqs[limit-1]
		next = AutomaticCursor{last.RepositoryID, last.PullRequestID, last.VersionID}
	}
	return reqs, next, nil
}

// selectPendingAutomatic has the order of automatic_version_requests_pending_idx within
// one client, but descending. PostgreSQL can therefore scan that index backward from the
// cursor, but it can still visit published and ended requests until a vacuum. The state has
// to stay a literal, because a parameter can keep the planner from using a partial index.
// The query compares the due time with clock_timestamp(), as claimAutomatic does.
//
// The bound on p follows from the join and the cursor, but PostgreSQL doesn't derive
// it. Without it, a merge join reads every pull request before the cursor again.
const selectPendingAutomatic = `
SELECT r.repository_id, r.pull_request_id, r.version_id, r.previous_version_id, r.source_seq::text,
	r.org, r.repo, r.marker, r.forge_client_id, p.current_version_id, p.state, r.next_send_at <= clock_timestamp()
FROM margit_collaboration.automatic_version_requests r
JOIN margit_collaboration.pull_requests p ON p.repository_id = r.repository_id AND p.id = r.pull_request_id
WHERE r.forge_client_id = $1 AND r.state = 'pending'
	AND (r.repository_id, r.pull_request_id, r.version_id) < ($2, $3, $4)
	AND (p.repository_id, p.id) <= ($2, $3)
ORDER BY r.repository_id DESC, r.pull_request_id DESC, r.version_id DESC
LIMIT $5`
