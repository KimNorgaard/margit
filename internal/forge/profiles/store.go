package profiles

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
)

// ErrNotFound means the account has no profile.
var ErrNotFound = errors.New("profiles: account has no profile")

// Assign returns the handle of the account's profile and creates the profile
// if there is none. An existing handle never changes, whatever the claims and
// settings are now.
//
// The caller has authenticated the account, and the claims come from the ID
// token of the same sign-in. After an error the profile may exist, because the
// reply to the commit can be lost. Calling Assign again is safe. If the schema
// doesn't match this build, it returns the errors of collabdb.Check.
func (h *Handles) Assign(ctx context.Context, db *sql.DB, accountID string, claims map[string]any) (string, error) {
	var handle string
	err := collabdb.Write(ctx, db, func(tx *sql.Tx) error {
		var err error
		handle, err = insert(ctx, tx, accountID, h.Select(accountID, claims))
		if errors.Is(err, ErrNotFound) {
			// Another account holds the handle.
			handle, err = insert(ctx, tx, accountID, DefaultHandle(accountID))
		}
		if errors.Is(err, ErrNotFound) {
			return fmt.Errorf("profiles: another account holds the default handle: %w", collabdb.ErrInconsistent)
		}
		return err
	})
	if err != nil {
		return "", err
	}
	return handle, nil
}

// Lookup returns the handle of the account's profile, or ErrNotFound if it has
// none. If the schema doesn't match this build, it returns the errors of
// collabdb.Check.
func Lookup(ctx context.Context, db *sql.DB, accountID string) (string, error) {
	var handle string
	err := collabdb.Read(ctx, db, func(tx *sql.Tx) error {
		var err error
		handle, err = scan(tx.QueryRowContext(ctx, selectHandle, accountID))
		return err
	})
	if err != nil {
		return "", err
	}
	return handle, nil
}

// LookupAll returns the handles of those accounts that have a profile, by account
// ID. Its errors are those of Lookup, except ErrNotFound.
func LookupAll(ctx context.Context, db *sql.DB, accountIDs []string) (map[string]string, error) {
	handles := make(map[string]string, len(accountIDs))
	err := collabdb.Read(ctx, db, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT account_id, handle FROM margit_collaboration.profiles WHERE account_id = ANY($1)`, accountIDs)
		if err != nil {
			return fmt.Errorf("profiles: read: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var account, handle string
			if err := rows.Scan(&account, &handle); err != nil {
				return fmt.Errorf("profiles: read: %w", err)
			}
			handles[account] = handle
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("profiles: read: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return handles, nil
}

const selectHandle = `SELECT handle FROM margit_collaboration.profiles WHERE account_id = $1`

// insert creates the profile unless the account has one, and returns the handle
// the account then has. It returns ErrNotFound if another account holds handle.
func insert(ctx context.Context, tx *sql.Tx, accountID, handle string) (string, error) {
	// Without a conflict target it covers both unique columns, and it waits for a
	// concurrent insert of either value to commit or roll back. The read below
	// sees that commit only because collabdb.Write uses READ COMMITTED.
	_, err := tx.ExecContext(ctx,
		`INSERT INTO margit_collaboration.profiles (account_id, handle) VALUES ($1, $2) ON CONFLICT DO NOTHING`,
		accountID, handle)
	if err != nil {
		return "", fmt.Errorf("profiles: insert: %w", err)
	}
	return scan(tx.QueryRowContext(ctx, selectHandle, accountID))
}

func scan(row *sql.Row) (string, error) {
	var handle string
	err := row.Scan(&handle)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("profiles: read: %w", err)
	}
	return handle, nil
}
