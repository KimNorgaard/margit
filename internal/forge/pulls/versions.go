package pulls

import (
	"context"
	"database/sql"
	"fmt"
	"math"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
)

// ListVersions returns up to limit published versions of a pull request, the ID
// of its current version, and whether more follow. Author is empty in all of
// them, because ListVersions doesn't read it. They are in descending order of ID,
// which is newest first to the millisecond. The clocks of two pods can differ, so
// the current version need not come first, and it need not be on the page. before
// is the last ID of the previous page, and "" for the first page.
//
// It returns ErrNotFound if the pull request isn't in the repository. The caller
// has checked read access to the repository and that limit is positive. If the
// schema doesn't match this build, it returns the errors of collabdb.Check.
func ListVersions(ctx context.Context, db *sql.DB, repositoryID, pullRequestID, before string, limit int) (versions []Version, current string, more bool, err error) { //nolint:revive // argument-limit: both IDs and the page.
	if before == "" {
		before = "8" // As in List.
	}
	err = collabdb.ReadRepository(ctx, db, repositoryID, func(tx *sql.Tx) error {
		// One row past limit tells whether more follow, as in List.
		rows, err := tx.QueryContext(ctx, selectVersions, repositoryID, pullRequestID, before, min(limit, math.MaxInt-1)+1)
		if err != nil {
			return fmt.Errorf("pulls: list versions: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var v Version
			if err := rows.Scan(&current, &v.ID, &v.SourceRef, &v.TargetRef, &v.SourceOID, &v.TargetOID, &v.MergeBaseOID, &v.CreatedAt); err != nil {
				return fmt.Errorf("pulls: read version: %w", err)
			}
			if v.ID != "" {
				versions = append(versions, v)
			}
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("pulls: list versions: %w", err)
		}
		if current == "" {
			return ErrNotFound
		}
		return nil
	})
	if err != nil {
		return nil, "", false, err
	}
	if len(versions) > limit {
		return versions[:limit], current, true, nil
	}
	return versions, current, false, nil
}

// selectVersions reads the page and the current version's ID in one statement,
// because a refresh can commit between two. An empty page is one row with an empty
// v.id, and no row means no such pull request.
//
// The inner ORDER BY and LIMIT make the page a range of the primary key.
const selectVersions = `
SELECT p.current_version_id, coalesce(v.id, ''), coalesce(v.source_ref, ''), coalesce(v.target_ref, ''),
	coalesce(v.source_oid, ''), coalesce(v.target_oid, ''), coalesce(v.merge_base_oid, ''), coalesce(v.created_at, p.created_at)
FROM margit_collaboration.pull_requests p
LEFT JOIN LATERAL (
	SELECT id, source_ref, target_ref, source_oid, target_oid, merge_base_oid, created_at
	FROM margit_collaboration.pull_request_versions
	WHERE repository_id = p.repository_id AND pull_request_id = p.id AND id < $3
	ORDER BY id DESC LIMIT $4
) v ON true
WHERE p.repository_id = $1 AND p.id = $2
ORDER BY v.id DESC`
