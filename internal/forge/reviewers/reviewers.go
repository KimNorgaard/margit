// Package reviewers stores the consent of people to be found as reviewers in a
// repository.
// See docs/adr/0084-reviewer-search-and-assignment.md and
// docs/adr/0078-forge-persistence.md.
package reviewers

import (
	"bytes"
	"context"
	"crypto/sha512"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
)

var (
	// ErrInvalid means the idempotency key is malformed.
	ErrInvalid = errors.New("reviewers: invalid request")

	// ErrConflict means the caller already used the idempotency key in this
	// repository for a different request.
	ErrConflict = errors.New("reviewers: idempotency key was used for another request")

	// ErrNoProfile means the account has no profile, so it can't be listed.
	ErrNoProfile = errors.New("reviewers: account has no profile")
)

const maxKey = 255

// Request is the input of AddListing and WithdrawListing. The key comes from
// the caller's request, and everything else from storage's answers.
type Request struct {
	RepositoryID string
	AccountID    string

	// Subject is the issuer-qualified subject of the login that acted. It can
	// hold NUL. The key records it, and a retry doesn't change it.
	Subject string

	IdempotencyKey string // 1 to 255 visible ASCII characters
}

// AddListing lists the caller as a reviewer in the repository for 30 days from
// now, or renews the listing, and returns when it expires. It returns
// ErrNoProfile if the account has no profile.
//
// On every request, retries included, the caller authenticates the person and
// checks write access. The idempotency key belongs to the account and the
// repository, and WithdrawListing and the operations of package pulls use the
// same keys. A retry returns the first result and changes nothing, even if the
// listing has been renewed, withdrawn or deleted since or the login differs now.
// Any other use of the key returns ErrConflict.
//
// After any other error the listing may exist, because the reply to the commit
// can be lost. Retrying with the same key is safe. If the schema doesn't match
// this build, it returns the errors of collabdb.Check.
func AddListing(ctx context.Context, db *sql.DB, r Request) (expiresAt time.Time, err error) {
	res, err := write(ctx, db, r, change{"list reviewer", upsertListing})
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, ErrNoProfile
	}
	if err != nil {
		return time.Time{}, err
	}
	return res.Time, nil
}

// WithdrawListing removes the caller's listing in the repository, expired or
// not. It succeeds if there is none. Assignments stay. The rules of AddListing
// for access, retries and errors apply, so a retry leaves a listing that was
// made after the first request.
func WithdrawListing(ctx context.Context, db *sql.DB, r Request) error {
	_, err := write(ctx, db, r, change{"withdraw reviewer", deleteListing})
	return err
}

// change is a statement that claims a key and changes the listing, or does
// neither. Its parameters are the repository, the account, the key, the digest
// of the operation and the acting subject.
type change struct{ operation, statement string }

// write makes the change unless r's key is taken. It returns the expiry recorded
// with the key, and sql.ErrNoRows if nothing ever claimed the key.
func write(ctx context.Context, db *sql.DB, r Request, c change) (sql.NullTime, error) {
	if err := checkKey(r.IdempotencyKey); err != nil {
		return sql.NullTime{}, err
	}
	digest := digestOf(c.operation)
	var expiresAt sql.NullTime
	err := collabdb.Write(ctx, db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, c.statement,
			r.RepositoryID, r.AccountID, r.IdempotencyKey, digest, []byte(r.Subject))
		if err != nil {
			return fmt.Errorf("reviewers: change listing: %w", err)
		}
		var stored []byte
		err = tx.QueryRowContext(ctx, selectKey, r.RepositoryID, r.AccountID, r.IdempotencyKey).Scan(&stored, &expiresAt)
		if err != nil {
			return fmt.Errorf("reviewers: look up idempotency key: %w", err)
		}
		if !bytes.Equal(stored, digest) {
			return ErrConflict
		}
		return nil
	})
	return expiresAt, err
}

func checkKey(key string) error {
	if key == "" || len(key) > maxKey || strings.ContainsFunc(key, func(c rune) bool { return c < '!' || c > '~' }) {
		return fmt.Errorf("%w: the idempotency key must be 1 to %d visible ASCII characters", ErrInvalid, maxKey)
	}
	return nil
}

// digestOf hashes an operation. Its other inputs are in the key's row, or come
// from the login, which a retry may change.
//
// Stored digests are compared with new ones, so a changed name turns retries
// into conflicts. The name must also differ from those that package pulls uses.
func digestOf(operation string) []byte {
	sum := sha512.Sum384([]byte(operation))
	return sum[:]
}

const selectKey = `
SELECT request_digest, listing_expires_at
FROM margit_collaboration.idempotency_keys
WHERE repository_id = $1 AND account_id = $2 AND idempotency_key = $3`

// upsertListing changes nothing if the account has no profile or the key is
// taken. ON CONFLICT waits for a concurrent insert of the key to end, and
// selectKey then sees its commit because collabdb.Write uses READ COMMITTED.
//
// The database's clock sets the expiry, so pods with different clocks agree. It
// adds hours, because a day in PostgreSQL can have 23 or 25 of them.
const upsertListing = `
WITH claimed AS (
	INSERT INTO margit_collaboration.idempotency_keys
		(repository_id, account_id, idempotency_key, request_digest, listing_operation, listing_expires_at, listing_subject)
	SELECT $1::text, account_id, $3::text, $4::bytea, 'list', now() + interval '720 hours', $5::bytea
	FROM margit_collaboration.profiles
	WHERE account_id = $2
	ON CONFLICT (repository_id, account_id, idempotency_key) DO NOTHING
	RETURNING repository_id, account_id, listing_subject, listing_expires_at
)
INSERT INTO margit_collaboration.reviewer_listings (repository_id, account_id, acting_subject, expires_at)
SELECT repository_id, account_id, listing_subject, listing_expires_at FROM claimed
ON CONFLICT (repository_id, account_id) DO UPDATE
SET acting_subject = excluded.acting_subject, expires_at = excluded.expires_at`

// deleteListing keeps the listing if the key is taken.
const deleteListing = `
WITH claimed AS (
	INSERT INTO margit_collaboration.idempotency_keys
		(repository_id, account_id, idempotency_key, request_digest, listing_operation, listing_subject)
	VALUES ($1, $2, $3, $4, 'withdraw', $5)
	ON CONFLICT (repository_id, account_id, idempotency_key) DO NOTHING
	RETURNING repository_id, account_id
)
DELETE FROM margit_collaboration.reviewer_listings l
USING claimed c
WHERE l.repository_id = c.repository_id AND l.account_id = c.account_id`
