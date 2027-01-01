package collabdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
)

// ErrUnavailable means that the repository cannot admit collaboration work.
// Git and lightweight browsing do not consult this check.
var ErrUnavailable = errors.New("collabdb: repository collaboration unavailable")

type enrollmentKey struct{}

var repositoryID = regexp.MustCompile(`^[0-7][0-9A-HJKMNP-TV-Z]{25}$`)

// ValidRepositoryID accepts canonical repository ULIDs.
func ValidRepositoryID(id string) bool { return repositoryID.MatchString(id) }

// WithEnrollment records the pod's configured repository IDs on the base context
// for requests and background workers. A database restore cannot change this set.
func WithEnrollment(ctx context.Context, ids []string) (context.Context, error) {
	enrolled := make(map[string]bool, len(ids))
	for _, id := range ids {
		if !ValidRepositoryID(id) || enrolled[id] {
			return nil, errors.New("collabdb: invalid or repeated enrollment ID")
		}
		enrolled[id] = true
	}
	return context.WithValue(ctx, enrollmentKey{}, enrolled), nil
}

func expectsProjection(ctx context.Context, id string) bool {
	enrolled, ok := ctx.Value(enrollmentKey{}).(map[string]bool)
	return ok && enrolled[id]
}

func admits(expected, present, open bool) bool {
	return expected == present && (!present || open)
}

// CheckRepository admits one request or job for an ID resolved by storage.
// No configured enrollment means no control row may exist, even if a different
// pod enrolled the repository. Work admitted before a block can finish.
func CheckRepository(ctx context.Context, db *sql.DB, id string) error {
	return Read(ctx, db, func(tx *sql.Tx) error {
		return CheckRepositoryTx(ctx, tx, id)
	})
}

// CheckRepositoryTx shares the caller's first collaboration read.
func CheckRepositoryTx(ctx context.Context, tx *sql.Tx, id string) error {
	if !ValidRepositoryID(id) {
		return ErrUnavailable
	}
	expected := expectsProjection(ctx, id)
	if !expected {
		installed, err := projectionInstalled(ctx, tx)
		if err != nil {
			return err
		}
		if !installed {
			return nil
		}
	}
	var present, open bool
	err := tx.QueryRowContext(ctx, `SELECT c.repository_id IS NOT NULL,
 `+openControl+`
 FROM margit_projection.schema_version v
 LEFT JOIN margit_projection.control c ON c.repository_id=$1
 WHERE v.version=1`, id).Scan(&present, &open)
	if err != nil {
		return fmt.Errorf("collabdb: check projection state: %w", err)
	}
	if !admits(expected, present, open) {
		return ErrUnavailable
	}
	return nil
}

// ReadRepository checks admission before reading collaboration records.
func ReadRepository(ctx context.Context, db *sql.DB, id string, f func(*sql.Tx) error) error {
	return Read(ctx, db, func(tx *sql.Tx) error {
		if err := CheckRepositoryTx(ctx, tx, id); err != nil {
			return err
		}
		return f(tx)
	})
}

// WriteRepository checks admission before changing collaboration records.
func WriteRepository(ctx context.Context, db *sql.DB, id string, f func(*sql.Tx) error) error {
	return Write(ctx, db, func(tx *sql.Tx) error {
		if err := CheckRepositoryTx(ctx, tx, id); err != nil {
			return err
		}
		return f(tx)
	})
}

// The projection schema is optional. A missing table inside it is an error.
func projectionInstalled(ctx context.Context, tx *sql.Tx) (bool, error) {
	var installed bool
	if err := tx.QueryRowContext(ctx, `SELECT pg_catalog.to_regnamespace('margit_projection') IS NOT NULL`).Scan(&installed); err != nil {
		return false, fmt.Errorf("collabdb: check projection schema: %w", err)
	}
	return installed, nil
}

const openControl = `c.state IS NOT DISTINCT FROM 'open' AND c.target_seq IS NOT NULL AND c.target_id IS NOT NULL
 AND c.cursor_seq IS NOT NULL AND c.cursor_id IS NOT NULL`

// AvailableRepositories checks one page of assignments without a round trip per repository.
func AvailableRepositories(ctx context.Context, tx *sql.Tx, ids []string) (map[string]bool, error) {
	available := make(map[string]bool, len(ids))
	if len(ids) == 0 {
		return available, nil
	}
	installed, err := projectionInstalled(ctx, tx)
	if err != nil {
		return nil, err
	}
	if !installed {
		for _, id := range ids {
			available[id] = ValidRepositoryID(id) && !expectsProjection(ctx, id)
		}
		return available, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT r.id, c.repository_id IS NOT NULL, `+openControl+`
 FROM pg_catalog.unnest($1::text[]) r(id)
 CROSS JOIN margit_projection.schema_version v
 LEFT JOIN margit_projection.control c ON c.repository_id=r.id COLLATE "C"
 WHERE v.version=1`, ids)
	if err != nil {
		return nil, fmt.Errorf("collabdb: check page: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id string
		var present, open bool
		if err := rows.Scan(&id, &present, &open); err != nil {
			return nil, fmt.Errorf("collabdb: scan availability: %w", err)
		}
		available[id] = ValidRepositoryID(id) && admits(expectsProjection(ctx, id), present, open)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("collabdb: read page: %w", err)
	}
	if len(available) == 0 {
		return nil, ErrUnavailable
	}
	return available, nil
}
