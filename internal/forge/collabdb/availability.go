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

// WithEnrollment records the pod's configured repository IDs on the base context
// for requests and background workers. A database restore cannot change this set.
func WithEnrollment(ctx context.Context, ids []string) (context.Context, error) {
	enrolled := make(map[string]bool, len(ids))
	for _, id := range ids {
		if !repositoryID.MatchString(id) || enrolled[id] {
			return nil, errors.New("collabdb: invalid or repeated enrollment ID")
		}
		enrolled[id] = true
	}
	return context.WithValue(ctx, enrollmentKey{}, enrolled), nil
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
	if !repositoryID.MatchString(id) {
		return ErrUnavailable
	}
	enrolled, ok := ctx.Value(enrollmentKey{}).(map[string]bool)
	expected := ok && enrolled[id]
	if !expected {
		// The projection schema is optional. A missing table inside it is an error.
		var installed bool
		if err := tx.QueryRowContext(ctx, `SELECT pg_catalog.to_regnamespace('margit_projection') IS NOT NULL`).Scan(&installed); err != nil {
			return fmt.Errorf("collabdb: check projection schema: %w", err)
		}
		if !installed {
			return nil
		}
	}
	var present, open bool
	err := tx.QueryRowContext(ctx, `SELECT c.repository_id IS NOT NULL,
 c.state IS NOT DISTINCT FROM 'open' AND c.target_seq IS NOT NULL AND c.target_id IS NOT NULL
 AND c.cursor_seq IS NOT NULL AND c.cursor_id IS NOT NULL
 FROM margit_projection.schema_version v
 LEFT JOIN margit_projection.control c ON c.repository_id=$1
 WHERE v.version=1`, id).Scan(&present, &open)
	if err != nil {
		return fmt.Errorf("collabdb: check projection state: %w", err)
	}
	if present != expected || present && !open {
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
