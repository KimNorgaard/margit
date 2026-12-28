package pulls

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
)

// OpenVersion is the current version of an open pull request, with what a question to
// storage about its branches has to name.
type OpenVersion struct {
	Version VersionRef

	// Org and Repo name the repository in storage's paths. The name can lead to another
	// repository by now, so only Version.RepositoryID identifies it. Two pull requests of
	// one repository can hold different names.
	Org, Repo string

	// Marker is the review marker that the version was registered with.
	Marker string
}

// OpenVersionCursor is a position in the list of open versions. The zero value is before
// the first one.
type OpenVersionCursor struct{ repositoryID, pullRequestID string }

// OpenVersions returns up to limit current versions after the cursor, of every
// repository, whose source branch storage can be asked about. They are in descending
// order of repository ID and then pull request ID, and a pull request has at most one. It
// changes nothing and sends nothing to storage.
//
// A version is in the list if its pull request is open and has the repository's name, and
// the version was published with its registration. For an automatic version, the marker is
// that of the registration that opened the pull request. These are the versions for which
// ReserveAutomaticVersion takes a report with that marker. A pull request with a pending
// merge isn't open, and is in the list again after a cancellation. The list leaves out a
// pull request whose records contradict each other, so it doesn't keep the others from
// being polled.
//
// All of it can change after this read, and ReserveAutomaticVersion checks it again. The
// caller has to check that Org and Repo still lead to the repository ID.
//
// next is where the following call continues. A page with fewer than limit versions ends
// the round, so next is the zero value and that call starts again. If the last page is
// full, it takes one more call, which returns no versions, to end the round. The cursor
// strictly decreases in a round and names no version, so neither new pull requests nor
// new versions keep a round from ending or make it skip a pull request.
//
// After an error next is the cursor of the call, so a retry skips nothing. The limit has
// to be positive. If the schema doesn't match this build, it returns the errors of
// collabdb.Check.
//
// See docs/adr/0112-automatic-pull-request-versions.md#forge.
func OpenVersions(ctx context.Context, db *sql.DB, after OpenVersionCursor, limit int) (versions []OpenVersion, next OpenVersionCursor, err error) {
	if limit < 1 {
		return nil, after, errors.New("pulls: the limit of open versions isn't positive")
	}
	from := after
	if from == (OpenVersionCursor{}) {
		from.repositoryID = "~" // Sorts after every ULID.
	}
	err = collabdb.Read(ctx, db, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, selectOpenVersions, from.repositoryID, from.pullRequestID, limit)
		if err != nil {
			return fmt.Errorf("pulls: list open versions: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var v OpenVersion
			if err := rows.Scan(&v.Version.RepositoryID, &v.Version.PullRequestID, &v.Version.VersionID, &v.Org, &v.Repo, &v.Marker); err != nil {
				return fmt.Errorf("pulls: read an open version: %w", err)
			}
			versions = append(versions, v)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("pulls: list open versions: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, after, err
	}
	if len(versions) == limit {
		last := versions[limit-1].Version
		next = OpenVersionCursor{last.RepositoryID, last.PullRequestID}
	}
	return versions, next, nil
}

// selectOpenVersions reads a page backward from the cursor in the order of
// pull_requests_open_idx, which holds only the pull requests that can be in the list.
// The states and the null tests have to stay literals, because a parameter can keep the
// planner from using a partial index.
//
// The subquery finds the marker as VersionRef.registered and scan do, and is null for a
// version that they refuse. Each kind of version has a lookup of its own, so that a
// person's registration is found by its whole key and the opening in
// pull_request_registrations_opening_idx. One condition for both kinds would read every
// registration of the pull request. The LIMIT keeps the subquery from becoming a join,
// which could read the versions of every pull request.
const selectOpenVersions = `
SELECT p.repository_id, p.id, p.current_version_id, p.org, p.repo, registered.marker
FROM margit_collaboration.pull_requests p
CROSS JOIN LATERAL (
	SELECT CASE
		WHEN v.automatic_source_seq IS NULL THEN (
			SELECT r.marker FROM margit_collaboration.pull_request_registrations r
			WHERE r.repository_id = p.repository_id AND r.pull_request_id = p.id AND r.version_id = p.current_version_id
				AND r.state = 'published')
		WHEN NOT EXISTS (
			SELECT FROM margit_collaboration.pull_request_registrations r
			WHERE r.repository_id = p.repository_id AND r.pull_request_id = p.id AND r.version_id = p.current_version_id)
		THEN (
			SELECT min(r.marker) FROM margit_collaboration.pull_request_registrations r
			WHERE r.repository_id = p.repository_id AND r.pull_request_id = p.id
				AND r.expected_version_id IS NULL AND r.state = 'published'
			HAVING count(*) = 1)
		END AS marker
	FROM margit_collaboration.pull_request_versions v
	WHERE v.repository_id = p.repository_id AND v.pull_request_id = p.id AND v.id = p.current_version_id
	LIMIT 1
) registered
WHERE p.state = 'open' AND p.org IS NOT NULL AND (p.repository_id, p.id) < ($1, $2)
	AND registered.marker IS NOT NULL
ORDER BY p.repository_id DESC, p.id DESC
LIMIT $3`
