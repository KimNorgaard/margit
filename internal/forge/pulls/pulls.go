// Package pulls stores, refreshes and closes pull requests, and stores their
// immutable versions and the comments on them. It serves the Forge API routes
// for them (Spec 14).
// See docs/adr/0076-pull-request-versions.md and
// docs/adr/0078-forge-persistence.md.
package pulls

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha512"
	"database/sql"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
)

var (
	// ErrInvalid means the title, a branch, the body or position of a comment or the
	// idempotency key is malformed.
	ErrInvalid = errors.New("pulls: invalid request")

	// ErrConflict means the caller already used the idempotency key in this
	// repository for a different request.
	ErrConflict = errors.New("pulls: idempotency key was used for another request")

	// ErrNotFound means the repository has no pull request with the ID, or none
	// that the caller opened with the idempotency key, or that the pull request
	// has no version with the ID, or that the version has no comment with the ID
	// of the parent.
	ErrNotFound = errors.New("pulls: no such pull request, version or parent comment")

	// errInconsistent means that the database holds a version in a form that no
	// publication writes, so nothing says who made it or what storage has.
	errInconsistent = fmt.Errorf("pulls: the records of a version contradict each other: %w", collabdb.ErrInconsistent)
)

const (
	stateOpen = "open"
	maxKey    = 255
)

// Actor is a person as storage authenticated them.
type Actor struct {
	AccountID string

	// Subject is the issuer-qualified subject of the login that acted. It can
	// hold NUL.
	Subject string
}

// Version is one immutable comparison of a pull request.
type Version struct {
	ID string

	// Author is empty for a version that the forge registered by itself
	// (docs/adr/0112-automatic-pull-request-versions.md).
	Author Actor

	// SourceRef and TargetRef are full names and need not be UTF-8.
	SourceRef, TargetRef               string
	SourceOID, TargetOID, MergeBaseOID string
	CreatedAt                          time.Time

	// automatic tells a version without an author from one whose author wasn't read,
	// as in ListVersions. Only scan sets it.
	automatic bool
}

// PullRequest is a pull request with one of its versions.
type PullRequest struct {
	RepositoryID, ID string
	Opener           Actor
	Title            string
	State            string // open, merging, merged or closed
	CreatedAt        time.Time

	// Description is the current text, whichever version Version is. Its revision
	// is 1 when the pull request is opened, and EditedAt is null until the first
	// edit.
	Description         string
	DescriptionRevision int64
	DescriptionEditedAt sql.NullTime

	Version Version

	// Registered means that Version was published with its registration in storage.
	// It never changes. Storage can still refuse every approval of Version, for
	// example because nobody knows who introduced one of its commits.
	Registered bool
}

// OpenRequest is the input of Open and Replay. The title, the refs and the key
// come from the caller's request, and everything else from storage's answers.
type OpenRequest struct {
	RepositoryID   string
	Opener         Actor
	IdempotencyKey string // 1 to 255 visible ASCII characters

	Title                string
	Description          string // can be empty
	SourceRef, TargetRef string

	// The tips and their merge base come from one manifest snapshot. Replay
	// ignores them.
	SourceOID, TargetOID, MergeBaseOID string
}

// Open creates a pull request with its first version and returns it. It isn't
// registered in storage, so it never qualifies for independent review.
//
// On every request, retries included, the caller authenticates the opener,
// checks write access and calls Replay. Only if Replay returns ErrNotFound does
// it compare the branches and call Open.
//
// The idempotency key belongs to the opener's account and the repository, and
// AddComment, Close and Refresh use the same keys. A concurrent request can use
// it after Replay missed. If that was for the same title, description and refs,
// Open returns the pull request as it was first opened, but with the description
// that it has now, even if the OIDs or the login differ. Otherwise it returns
// ErrConflict, or ErrUnpublished if the same request started a registration.
//
// After any other error the pull request may exist, because the reply to the
// commit can be lost. Retrying with the same key is safe. If the schema doesn't
// match this build, it returns the errors of collabdb.Check.
func Open(ctx context.Context, db *sql.DB, r OpenRequest) (PullRequest, error) {
	if err := r.check(); err != nil {
		return PullRequest{}, err
	}
	var pr PullRequest
	err := collabdb.Write(ctx, db, func(tx *sql.Tx) error {
		now := time.Now()
		_, err := tx.ExecContext(ctx, insertPull,
			r.RepositoryID, newID(now), newID(now), r.Opener.AccountID, []byte(r.Opener.Subject),
			[]byte(r.SourceRef), []byte(r.TargetRef), r.SourceOID, r.TargetOID, r.MergeBaseOID,
			r.IdempotencyKey, r.digest(), r.Title, r.Description)
		if err != nil {
			return fmt.Errorf("pulls: insert: %w", err)
		}
		pr, err = byKey(ctx, tx, r)
		return err
	})
	if err != nil {
		return PullRequest{}, err
	}
	return pr, nil
}

// Replay returns what Open returned for the same request, or ErrNotFound if
// the opener hasn't used the idempotency key in the repository. If the key was
// used for another title or description, other refs or another operation, it
// returns ErrConflict. If the same request started a registration that isn't
// published, it returns ErrUnpublished and nothing about the registration.
//
// The caller has authenticated the opener and checked write access for this
// request, but hasn't compared the branches. Replay ignores the OIDs of r, so a
// retry works after a branch was deleted. If the schema doesn't match this
// build, it returns the errors of collabdb.Check.
func Replay(ctx context.Context, db *sql.DB, r OpenRequest) (PullRequest, error) {
	if err := r.check(); err != nil {
		return PullRequest{}, err
	}
	var pr PullRequest
	err := collabdb.ReadRepository(ctx, db, r.RepositoryID, func(tx *sql.Tx) error {
		var err error
		pr, err = byKey(ctx, tx, r)
		return err
	})
	if err != nil {
		return PullRequest{}, err
	}
	return pr, nil
}

// byKey returns the pull request that r's idempotency key created, as it was
// first opened, even if it is closed now.
func byKey(ctx context.Context, tx *sql.Tx, r OpenRequest) (PullRequest, error) {
	k := keyUse{r.RepositoryID, r.Opener.AccountID, r.IdempotencyKey, r.digest()}
	res, err := k.result(ctx, tx)
	if err != nil {
		return PullRequest{}, err
	}
	pr, err := scan(tx.QueryRowContext(ctx, selectVersion, r.RepositoryID, res.pullRequestID, res.versionID))
	if err != nil {
		return PullRequest{}, err
	}
	pr.State = stateOpen
	return pr, nil
}

// keyUse is one request's use of an idempotency key.
type keyUse struct {
	repositoryID, accountID, key string
	digest                       []byte
}

// keyResult names what the first request with a key created or closed. For a
// refresh that is the new version. commentID is null unless it was a comment.
type keyResult struct {
	pullRequestID, versionID string
	commentID                sql.NullString
}

// result returns what the key was used for. It returns ErrNotFound if the
// account hasn't used the key in the repository, ErrConflict if it used the key
// for another request, and ErrUnpublished if the same request started a
// registration that has no result, or reserved a merge.
func (k keyUse) result(ctx context.Context, tx *sql.Tx) (keyResult, error) {
	var (
		res    keyResult
		stored []byte
	)
	err := tx.QueryRowContext(ctx, selectKey, k.repositoryID, k.accountID, k.key).
		Scan(&stored, &res.pullRequestID, &res.versionID, &res.commentID)
	if errors.Is(err, sql.ErrNoRows) {
		return keyResult{}, ErrNotFound
	}
	if err != nil {
		return keyResult{}, fmt.Errorf("pulls: look up idempotency key: %w", err)
	}
	if !bytes.Equal(stored, k.digest) {
		return keyResult{}, ErrConflict
	}

	if res.pullRequestID != "" {
		return res, nil
	}

	// Among the requests of this package, only a registration and a merge have a key
	// without a pull request. The key never changes, so the registration tells
	// whether it has a result. A merge has no registration here.
	err = tx.QueryRowContext(ctx, selectPublished, k.repositoryID, k.accountID, k.key).
		Scan(&res.pullRequestID, &res.versionID)
	if errors.Is(err, sql.ErrNoRows) {
		return keyResult{}, ErrUnpublished
	}
	if err != nil {
		return keyResult{}, fmt.Errorf("pulls: look up published registration: %w", err)
	}
	return res, nil
}

// Get returns a pull request of the repository with its current version, or
// ErrNotFound. The caller has checked read access to the repository. If the
// schema doesn't match this build, it returns the errors of collabdb.Check.
func Get(ctx context.Context, db *sql.DB, repositoryID, id string) (PullRequest, error) {
	return readOne(ctx, db, selectCurrent, repositoryID, id)
}

// GetVersion is Get with the version versionID in place of the current one. It
// returns ErrNotFound for a version of another pull request.
func GetVersion(ctx context.Context, db *sql.DB, repositoryID, id, versionID string) (PullRequest, error) {
	return readOne(ctx, db, selectVersion, repositoryID, id, versionID)
}

func readOne(ctx context.Context, db *sql.DB, query, repositoryID string, args ...any) (PullRequest, error) {
	var pr PullRequest
	err := collabdb.ReadRepository(ctx, db, repositoryID, func(tx *sql.Tx) error {
		var err error
		pr, err = scan(tx.QueryRowContext(ctx, query, append([]any{repositoryID}, args...)...))
		return err
	})
	if err != nil {
		return PullRequest{}, err
	}
	return pr, nil
}

// List returns up to limit pull requests of the repository, open and closed,
// each with its current version, and whether more follow. Description is empty
// in all of them, because List doesn't read it. They are in descending order of
// ID, which is newest first to the millisecond. before is the last ID of the
// previous page, and "" for the first page. The caller has checked read access
// to the repository and that limit is positive. If the schema doesn't match this
// build, it returns the errors of collabdb.Check.
func List(ctx context.Context, db *sql.DB, repositoryID, before string, limit int) (prs []PullRequest, more bool, err error) {
	if before == "" {
		before = "8" // A ULID starts with 0 to 7, so every ID sorts before it.
	}
	err = collabdb.ReadRepository(ctx, db, repositoryID, func(tx *sql.Tx) error {
		// One row past limit tells whether more follow. The cap keeps the sum from
		// overflowing.
		rows, err := tx.QueryContext(ctx, selectPage, repositoryID, before, min(limit, math.MaxInt-1)+1)
		if err != nil {
			return fmt.Errorf("pulls: list: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			pr, err := scan(rows)
			if err != nil {
				return err
			}
			prs = append(prs, pr)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("pulls: list: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	if len(prs) > limit {
		return prs[:limit], true, nil
	}
	return prs, false, nil
}

var crockford = base32.NewEncoding("0123456789ABCDEFGHJKMNPQRSTVWXYZ").WithPadding(base32.NoPadding)

// newID returns a ULID for t: 48 bits of Unix milliseconds, then 80 random bits.
func newID(t time.Time) string {
	// A ULID is a 128-bit number in 26 base32 digits, but base32 packs bits from
	// the left. Four leading zero bytes align it, and add six digits to cut off.
	var b [20]byte
	binary.BigEndian.PutUint64(b[2:10], uint64(t.UnixMilli()))

	// crypto/rand.Read never returns an error.
	_, _ = rand.Read(b[10:])
	return crockford.EncodeToString(b[:])[6:]
}

// check covers what the caller's request holds. Git's other rules for branch
// names are left to storage, which finds both branches in the comparison before
// Open. The table's constraints refuse malformed values from storage.
//
// No error holds a value from the request, because the web UI logs the error of a
// form (docs/adr/0090-browser-review-actions.md#registration-and-retries).
func (r OpenRequest) check() error {
	if err := checkText("title", r.Title); err != nil {
		return err
	}
	if err := checkDescription(r.Description); err != nil {
		return err
	}
	if err := checkKey(r.IdempotencyKey); err != nil {
		return err
	}
	if r.SourceRef == r.TargetRef {
		return fmt.Errorf("%w: source and target are the same branch", ErrInvalid)
	}
	for _, ref := range []string{r.SourceRef, r.TargetRef} {
		name, ok := strings.CutPrefix(ref, "refs/heads/")
		if !ok || name == "" || strings.Contains(name, "\x00") {
			return fmt.Errorf("%w: a branch must be refs/heads/<name> without NUL", ErrInvalid)
		}
	}
	return nil
}

func checkText(what, s string) error {
	if s == "" || !utf8.ValidString(s) || strings.Contains(s, "\x00") {
		return fmt.Errorf("%w: the %s must be non-empty UTF-8 without NUL", ErrInvalid, what)
	}
	return nil
}

func checkKey(key string) error {
	if key == "" || len(key) > maxKey || strings.ContainsFunc(key, func(c rune) bool { return c < '!' || c > '~' }) {
		return fmt.Errorf("%w: the idempotency key must be 1 to %d visible ASCII characters", ErrInvalid, maxKey)
	}
	return nil
}

// digest covers only what the caller sent. The OIDs are left out, because a
// branch can move between a request and its retry. An empty description is left
// out too, because the digests from before descriptions have none.
func (r OpenRequest) digest() []byte {
	fields := []string{"open", r.SourceRef, r.TargetRef, r.Title}
	if r.Description != "" {
		fields = append(fields, r.Description)
	}
	return digestOf(fields...)
}

// digestOf hashes an operation and its fields. NUL separates them
// unambiguously, because no request with NUL in a field is stored.
//
// Stored digests are compared with new ones, so a changed encoding turns
// retries into conflicts.
func digestOf(fields ...string) []byte {
	sum := sha512.Sum384([]byte(strings.Join(fields, "\x00")))
	return sum[:]
}

// selectKey reads the key of a reviewer listing too, which names no pull request.
const selectKey = `
SELECT request_digest, coalesce(pull_request_id, ''), coalesce(version_id, ''), comment_id
FROM margit_collaboration.idempotency_keys
WHERE repository_id = $1 AND account_id = $2 AND idempotency_key = $3`

// selectPublished is separate from selectKey so that a comment doesn't need to read
// the table of registrations.
const selectPublished = `
SELECT r.pull_request_id, r.version_id
FROM margit_collaboration.idempotency_keys k
JOIN margit_collaboration.pull_request_registrations r
	ON r.repository_id = k.repository_id AND r.pull_request_id = k.registration_pull_request_id
	AND r.version_id = k.registration_version_id
WHERE k.repository_id = $1 AND k.account_id = $2 AND k.idempotency_key = $3 AND r.state = 'published'`

// insertPull inserts all three rows, or none if the key is taken. ON CONFLICT
// waits for a concurrent insert of the key to end, and a later statement sees
// its commit because collabdb.Write uses READ COMMITTED. PostgreSQL checks the
// foreign keys after the whole statement, when all rows exist.
const insertPull = `
WITH claimed AS (
	INSERT INTO margit_collaboration.idempotency_keys
		(repository_id, pull_request_id, version_id, account_id, idempotency_key, request_digest)
	VALUES ($1, $2, $3, $4, $11, $12)
	ON CONFLICT (repository_id, account_id, idempotency_key) DO NOTHING
	RETURNING repository_id, pull_request_id, version_id, account_id
), version AS (
	INSERT INTO margit_collaboration.pull_request_versions
		(repository_id, pull_request_id, id, author_account_id, author_subject,
		 source_ref, target_ref, source_oid, target_oid, merge_base_oid)
	SELECT repository_id, pull_request_id, version_id, account_id, $5::bytea,
		$6::bytea, $7::bytea, $8::text, $9::text, $10::text
	FROM claimed
	RETURNING repository_id, pull_request_id, id, author_account_id, author_subject
)
INSERT INTO margit_collaboration.pull_requests
	(repository_id, id, opener_account_id, opener_subject, title, description, current_version_id)
SELECT repository_id, pull_request_id, author_account_id, author_subject, $13::text, $14::text, id FROM version`

// The last column tells whether an automatic version belongs to a pull request that
// was opened with exactly one published registration. It finds the opening as
// selectOpeningMarker does, because created_at can be that of a later version too.
const (
	selectPull = selectBefore + `p.description` + selectAfter

	// selectListed leaves the text empty, because a hundred descriptions can be
	// 1.6 MB.
	selectListed = selectBefore + `''::text` + selectAfter

	selectBefore = `
SELECT p.repository_id, p.id, p.opener_account_id, p.opener_subject, p.title, p.state, p.created_at,
	`
	selectAfter = `, p.description_revision, p.description_edited_at,
	v.id, coalesce(v.author_account_id, ''), coalesce(v.author_subject, ''), v.source_ref, v.target_ref,
	v.source_oid, v.target_oid, v.merge_base_oid, v.created_at, v.automatic_source_seq IS NOT NULL,
	coalesce((
		SELECT r.state FROM margit_collaboration.pull_request_registrations r
		WHERE r.repository_id = v.repository_id AND r.pull_request_id = v.pull_request_id AND r.version_id = v.id), ''),
	v.automatic_source_seq IS NOT NULL AND (
		SELECT count(*) = 1 FROM margit_collaboration.pull_request_registrations r
		WHERE r.repository_id = p.repository_id AND r.pull_request_id = p.id
			AND r.expected_version_id IS NULL AND r.state = 'published')
FROM margit_collaboration.pull_requests p
JOIN margit_collaboration.pull_request_versions v ON v.repository_id = p.repository_id AND v.pull_request_id = p.id
`
)

const (
	selectCurrent = selectPull + `WHERE p.repository_id = $1 AND p.id = $2 AND v.id = p.current_version_id`
	selectVersion = selectPull + `WHERE p.repository_id = $1 AND p.id = $2 AND v.id = $3`
	selectPage    = selectListed + `WHERE p.repository_id = $1 AND p.id < $2 AND v.id = p.current_version_id ORDER BY p.id DESC LIMIT $3`
)

// scan reads a row of selectPull or selectListed.
//
// An automatic version is in the table only once storage has registered it, but
// storage does that only for a pull request that was opened with registration.
// Without that one, the version isn't Registered, and no merge of it is reserved. Its
// request holds the forge client, and the role that reads versions can't read it. A
// version with a registration by a person too is refused, because storage keeps one
// kind under an ID.
func scan(row interface{ Scan(dest ...any) error }) (PullRequest, error) {
	var (
		pr                  PullRequest
		registration        string // the state of a person's registration, and "" for none
		automaticRegistered bool
	)
	v := &pr.Version
	err := row.Scan(&pr.RepositoryID, &pr.ID, &pr.Opener.AccountID, &pr.Opener.Subject, &pr.Title, &pr.State, &pr.CreatedAt,
		&pr.Description, &pr.DescriptionRevision, &pr.DescriptionEditedAt,
		&v.ID, &v.Author.AccountID, &v.Author.Subject, &v.SourceRef, &v.TargetRef,
		&v.SourceOID, &v.TargetOID, &v.MergeBaseOID, &v.CreatedAt, &v.automatic, &registration, &automaticRegistered)
	if errors.Is(err, sql.ErrNoRows) {
		return PullRequest{}, ErrNotFound
	}
	if err != nil {
		return PullRequest{}, fmt.Errorf("pulls: read: %w", err)
	}
	if v.automatic != (v.Author == Actor{}) || v.automatic && registration != "" {
		return PullRequest{}, errInconsistent
	}
	pr.Registered = automaticRegistered || registration == statePublished
	return pr, nil
}
