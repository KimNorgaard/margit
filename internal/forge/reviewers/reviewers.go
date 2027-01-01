// Package reviewers stores the consent of people to be found as reviewers in a
// repository, assigns them to pull requests, lists who is assigned and removes
// them again.
// See docs/adr/0084-reviewer-search-and-assignment.md,
// docs/adr/0078-forge-persistence.md,
// docs/adr/0095-browser-reviewer-assignment.md and
// docs/adr/0097-reviewer-consent-after-restore.md.
package reviewers

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha512"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
)

var (
	// ErrInvalid means the idempotency key or the consent value is missing or
	// malformed.
	ErrInvalid = errors.New("reviewers: invalid request")

	// ErrStaleConsent means the consent value was made with another CSRF key, or
	// for another account or repository. It says nothing about earlier attempts
	// with the same idempotency key, which may have changed the listing.
	ErrStaleConsent = errors.New("reviewers: consent value is stale")

	// ErrConflict means the caller already used the idempotency key in this
	// repository for a different request.
	ErrConflict = errors.New("reviewers: idempotency key was used for another request")

	// ErrNoProfile means the account has no profile, so it can't be listed.
	ErrNoProfile = errors.New("reviewers: account has no profile")
)

const maxKey = 255

// Request is the input of AddListing and WithdrawListing. The idempotency key
// and the consent value come from the caller's request, and everything else
// from storage's answers.
type Request struct {
	RepositoryID string
	AccountID    string

	// Subject is the issuer-qualified subject of the login that acted. It can
	// hold NUL. The key records it, and a retry doesn't change it.
	Subject string

	IdempotencyKey string // 1 to 255 visible ASCII characters

	// Consent is the ConsentValue that the caller got before the person agreed.
	Consent string
}

// ConsentValue returns the value that a request of the account to list itself
// or withdraw in the repository must carry. It stays the same until the
// operator replaces the forge's CSRF key, which a restore requires, so a
// request from before the restore is refused afterwards.
//
// The caller authenticates the person and checks write access first. Both IDs
// come from storage's answers.
func ConsentValue(csrfKey [32]byte, accountID, repositoryID string) string {
	m := hmac.New(sha512.New384, csrfKey[:])
	m.Write([]byte(strings.Join([]string{"margit-reviewer-consent-v1", accountID, repositoryID}, "\x00")))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// AddListing lists the caller as a reviewer in the repository for 30 days from
// now, or renews the listing, and returns when it expires. It returns
// ErrNoProfile if the account has no profile.
//
// On every request, retries included, the caller authenticates the person and
// checks write access. AddListing then checks the consent value against csrfKey
// before it uses the database, and returns ErrStaleConsent if it doesn't match,
// also on a retry.
//
// The idempotency key belongs to the account and the repository, and
// WithdrawListing and the operations of package pulls use the same keys. A retry
// with the same consent value returns the first result and changes nothing, even
// if the listing has been renewed, withdrawn or deleted since or the login
// differs now. Any other use of the key returns ErrConflict.
//
// After any other error the listing may exist, because the reply to the commit
// can be lost. Retrying with the same key and consent value is safe. If the
// schema doesn't match this build, it returns the errors of collabdb.Check.
func AddListing(ctx context.Context, db *sql.DB, csrfKey [32]byte, r Request) (expiresAt time.Time, err error) {
	res, err := write(ctx, db, csrfKey, r, listReviewer)
	if err != nil {
		return time.Time{}, err
	}
	return res.Time, nil
}

// WithdrawListing removes the caller's listing in the repository, expired or
// not. It succeeds if there is none. Assignments stay. The rules of AddListing
// for access, consent, retries and errors apply, so a retry leaves a listing
// that was made after the first request.
func WithdrawListing(ctx context.Context, db *sql.DB, csrfKey [32]byte, r Request) error {
	_, err := write(ctx, db, csrfKey, r, withdrawReviewer)
	return err
}

// change is a statement that claims a key and changes the listing, or does
// neither. Its parameters are the repository, the account, the key, the request
// digest and the acting subject.
type change struct{ operation, statement string }

var (
	listReviewer     = change{"list reviewer", upsertListing}
	withdrawReviewer = change{"withdraw reviewer", deleteListing}
)

// write checks the key and the consent value of r and then commits c.
func write(ctx context.Context, db *sql.DB, csrfKey [32]byte, r Request, c change) (sql.NullTime, error) {
	if err := checkKey(r.IdempotencyKey); err != nil {
		return sql.NullTime{}, err
	}
	if err := checkConsent(csrfKey, r); err != nil {
		return sql.NullTime{}, err
	}
	return commit(ctx, db, r, c, digestOf(c.operation, r.Consent))
}

// commit makes the change unless r's key is taken. It returns the expiry recorded
// with the key, and ErrNoProfile if nothing ever claimed the key, which only the
// statement of listReviewer leaves open.
func commit(ctx context.Context, db *sql.DB, r Request, c change, digest []byte) (sql.NullTime, error) {
	var expiresAt sql.NullTime
	err := collabdb.WriteRepository(ctx, db, r.RepositoryID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, c.statement,
			r.RepositoryID, r.AccountID, r.IdempotencyKey, digest, []byte(r.Subject))
		if err != nil {
			return fmt.Errorf("reviewers: change listing: %w", err)
		}
		var stored []byte
		err = tx.QueryRowContext(ctx, selectKey, r.RepositoryID, r.AccountID, r.IdempotencyKey).Scan(&stored, &expiresAt)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNoProfile
		}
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

func checkConsent(csrfKey [32]byte, r Request) error {
	want := ConsentValue(csrfKey, r.AccountID, r.RepositoryID)

	// The decoder allocates in proportion to its input, so the length is checked
	// first. It also skips line breaks, which only the decoded length rules out.
	malformed := len(r.Consent) != len(want)
	if !malformed {
		b, err := base64.RawURLEncoding.DecodeString(r.Consent)
		malformed = err != nil || len(b) != sha512.Size384
	}
	if malformed {
		return fmt.Errorf("%w: the consent value must be %d characters of unpadded base64url", ErrInvalid, len(want))
	}
	if !hmac.Equal([]byte(r.Consent), []byte(want)) {
		return ErrStaleConsent
	}
	return nil
}

// digestOf hashes an operation and its consent value, separated by NUL. The
// value is empty for a form of the web UI, which has none. The
// other inputs are in the key's row, or come from the login, which a retry may
// change.
//
// Stored digests are compared with new ones, so a changed encoding turns
// retries into conflicts. The operation's name must also differ from those that
// package pulls uses.
func digestOf(operation, consent string) []byte {
	sum := sha512.Sum384([]byte(operation + "\x00" + consent))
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
