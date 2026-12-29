package pulls

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

var (
	// ErrMismatch means storage's registration has another value than the one that
	// the forge recorded, so it proves nothing about this request.
	ErrMismatch = fmt.Errorf("pulls: storage registered other values: %w", collabdb.ErrInconsistent)

	// ErrSuperseded means a close, a merge or another refresh came before the
	// publication.
	// The version is never shown, and every retry gets this error.
	ErrSuperseded = errors.New("pulls: the pull request changed before the publication")
)

// Publication is what a publication needs from storage for this request.
type Publication struct {
	// Registration is storage's own answer for the registration.
	Registration storageapiv1.Registration

	// Org and Repo are the name that the last write check resolved to the repository
	// ID. Only a new publication stores them, to find the repository without a person
	// later. The name can lead elsewhere by then, so only the ID identifies the
	// repository.
	Org, Repo string
}

// PublishOpen makes the pull request that StartOpenRegistration recorded for r
// visible, with its first version, and returns it. If the request was published
// before, PublishOpen returns what Replay does.
//
// On every request the caller authenticates the opener and checks write access
// and the repository ID again before it calls PublishOpen. Any login of the
// account can publish, and the recorded login stays the opener.
//
// It returns ErrMismatch, and leaves the registration pending, if a value of
// p.Registration differs from the recorded ones. It returns ErrNotFound if the
// account hasn't used the key in the repository, ErrConflict if it used the key for
// another request, and ErrNotPending if the registration was refused.
//
// After any other error the pull request may be published, because the reply to
// the commit can be lost. Retrying is safe. If the schema doesn't match this
// build, it returns the errors of collabdb.Check.
func PublishOpen(ctx context.Context, db *sql.DB, r OpenRequest, p Publication) (PullRequest, error) {
	if err := r.check(); err != nil {
		return PullRequest{}, err
	}
	return r.keyUse().publishIn(ctx, db, p, r, func(tx *sql.Tx) (PullRequest, error) {
		return byKey(ctx, tx, r)
	})
}

// PublishRefresh is PublishOpen for StartRefreshRegistration. It makes the
// registered version the current one. If the pull request is closed or merged, or
// has another current version than r names, it records that for good and returns
// ErrSuperseded. While a merge is pending it returns ErrMerging and leaves the
// registration pending, because the pull request opens again if the merge is
// canceled.
func PublishRefresh(ctx context.Context, db *sql.DB, r RefreshRequest, p Publication) (PullRequest, error) {
	if err := checkKey(r.IdempotencyKey); err != nil {
		return PullRequest{}, err
	}
	return r.keyUse().publishIn(ctx, db, p, OpenRequest{}, func(tx *sql.Tx) (PullRequest, error) {
		return r.recorded(ctx, tx)
	})
}

// publishIn publishes the registration of k and returns what result reads
// afterwards in the same transaction. open has the title and description of a new
// pull request, and is empty for a refresh.
func (k keyUse) publishIn(ctx context.Context, db *sql.DB, p Publication, open OpenRequest, result func(*sql.Tx) (PullRequest, error)) (PullRequest, error) {
	var (
		pr         PullRequest
		superseded bool
	)
	err := collabdb.Write(ctx, db, func(tx *sql.Tx) error {
		var err error
		superseded, err = k.publish(ctx, tx, p, open)
		if err != nil || superseded {
			return err
		}
		pr, err = result(tx)
		return err
	})
	if err != nil {
		return PullRequest{}, err
	}

	// An error inside the transaction would roll the state back.
	if superseded {
		return PullRequest{}, ErrSuperseded
	}
	return pr, nil
}

// publish reports whether the registration is superseded, and otherwise leaves
// it published unless it returns an error.
//
// It locks the registration, then the pull request, and never the key, which has
// its result once the registration is published.
func (k keyUse) publish(ctx context.Context, tx *sql.Tx, p Publication, open OpenRequest) (superseded bool, err error) {
	if _, err := tx.ExecContext(ctx, selectRegistration+` FOR UPDATE OF r`, k.repositoryID, k.accountID, k.key); err != nil {
		return false, fmt.Errorf("pulls: lock registration: %w", err)
	}

	// A new statement sees what another publication committed during the wait.
	reg, err := k.registration(ctx, tx)
	switch {
	case errors.Is(err, ErrPublished):
		return false, nil
	case err != nil:
		return false, err
	case reg.State == stateSuperseded:
		return true, nil
	case reg.State != statePending:
		return false, ErrNotPending
	}
	if err := reg.match(ctx, tx, p.Registration); err != nil {
		return false, err
	}

	ids := []any{reg.RepositoryID, reg.PullRequestID, reg.Version.ID}
	if reg.ExpectedVersionID == "" {
		if err := changeOne(ctx, tx, publishPull, append(ids, open.Title, open.Description, p.Org, p.Repo)...); err != nil {
			return false, err
		}
	} else {
		n, err := update(ctx, tx, publishCurrent, append(ids, reg.ExpectedVersionID, p.Org, p.Repo)...)
		if err != nil {
			return false, err
		}
		if n == 0 {
			expected := VersionRef{RepositoryID: reg.RepositoryID, PullRequestID: reg.PullRequestID, VersionID: reg.ExpectedVersionID}
			err := expected.unchanged(ctx, tx)
			if !errors.Is(err, ErrClosed) && !errors.Is(err, ErrMerged) && !errors.Is(err, ErrStale) {
				return false, err
			}
			return true, changeOne(ctx, tx, endRegistration, append(ids, stateSuperseded)...)
		}
	}
	if err := changeOne(ctx, tx, publishVersion, ids...); err != nil {
		return false, err
	}
	return false, changeOne(ctx, tx, endRegistration, append(ids, statePublished)...)
}

// match returns ErrMismatch unless every value of got is the recorded one.
func (r Registration) match(ctx context.Context, tx *sql.Tx, got storageapiv1.Registration) error {
	want, err := r.wanted(ctx, tx)
	if err != nil {
		return err
	}

	// Comparing whole values refuses a field that a later API adds until this
	// code knows it. Two refs can have the same text, so only the raw ones count.
	want.SourceRef, want.TargetRef = got.SourceRef, got.TargetRef
	if !reflect.DeepEqual(got, want) {
		return ErrMismatch
	}
	return nil
}

// wanted returns the only registration that storage may answer with for r,
// without the text of the refs. The opener and the first version of a later
// version come from the published pull request. If that was opened without
// registration, no answer can match, and wanted returns ErrMismatch. If several
// registrations claim to have opened it, wanted returns errInconsistent. An automatic
// version is always a later one.
func (r Registration) wanted(ctx context.Context, tx *sql.Tx) (storageapiv1.Registration, error) {
	v := r.Version
	opener, first := v.Author, v.ID
	if r.ExpectedVersionID != "" || v.automatic {
		var err error
		opener, first, err = readOpening(ctx, tx, r.RepositoryID, r.PullRequestID)
		if errors.Is(err, sql.ErrNoRows) {
			return storageapiv1.Registration{}, ErrMismatch
		}
		if err != nil {
			return storageapiv1.Registration{}, err
		}
	}
	return storageapiv1.Registration{
		RepositoryId: r.RepositoryID, Marker: r.Marker, PullRequestId: r.PullRequestID, VersionId: v.ID,
		OpenerAccountId: opener.AccountID, OpenerSubject: opener.Subject, FirstVersionId: first,
		AuthorAccountId: v.Author.AccountID, AuthorSubject: v.Author.Subject, Automatic: v.automatic,
		SourceRefRaw: []byte(v.SourceRef), TargetRefRaw: []byte(v.TargetRef),
		SourceOid: v.SourceOID, TargetOid: v.TargetOID, MergeBase: v.MergeBaseOID,
	}, nil
}

// readOpening returns the opener and the first version of a pull request that was
// opened with registration. Its error is sql.ErrNoRows if no published registration
// opened it, and errInconsistent if several claim to have, even with the same marker,
// because nothing tells which of them did.
func readOpening(ctx context.Context, tx *sql.Tx, repositoryID, id string) (opener Actor, first string, err error) {
	var openings int
	err = tx.QueryRowContext(ctx, selectOpening, repositoryID, id).Scan(&opener.AccountID, &opener.Subject, &first, &openings)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return Actor{}, "", sql.ErrNoRows
	case err != nil:
		return Actor{}, "", fmt.Errorf("pulls: read the opening of a pull request: %w", err)
	case openings != 1:
		return Actor{}, "", errInconsistent
	}
	return opener, first, nil
}

// changeOne runs a statement that has to change exactly one row.
func changeOne(ctx context.Context, tx *sql.Tx, query string, args ...any) error {
	n, err := update(ctx, tx, query, args...)
	if err == nil && n != 1 {
		return fmt.Errorf("pulls: a publication changed %d rows in place of 1: %w", n, collabdb.ErrInconsistent)
	}
	return err
}

const selectOpening = `
SELECT p.opener_account_id, p.opener_subject, min(r.version_id), count(*)
FROM margit_collaboration.pull_requests p
JOIN margit_collaboration.pull_request_registrations r
	ON r.repository_id = p.repository_id AND r.pull_request_id = p.id
	AND r.expected_version_id IS NULL AND r.state = 'published'
WHERE p.repository_id = $1 AND p.id = $2
GROUP BY p.repository_id, p.id`

// Both inserts copy created_at from the registration. The IDs were made at its
// start, and List sorts by them, so the time of the publication would contradict
// the order.
const (
	publishPull = `
INSERT INTO margit_collaboration.pull_requests
	(repository_id, id, opener_account_id, opener_subject, title, description, current_version_id, created_at, org, repo)
SELECT repository_id, pull_request_id, author_account_id, author_subject, $4::text, $5::text, version_id, created_at, $6::text, $7::text
FROM margit_collaboration.pull_request_registrations
WHERE repository_id = $1 AND pull_request_id = $2 AND version_id = $3`

	// A close, a merge or a refresh that holds the row makes this wait and then evaluate the
	// row that it committed.
	publishCurrent = `
UPDATE margit_collaboration.pull_requests
SET current_version_id = $3, org = $5, repo = $6
WHERE repository_id = $1 AND id = $2 AND current_version_id = $4 AND state = 'open'`

	// No constraint compares the refs of a registration with those of the version
	// that it replaces, so this inserts nothing if they differ.
	publishVersion = `
INSERT INTO margit_collaboration.pull_request_versions
	(repository_id, pull_request_id, id, author_account_id, author_subject,
	 source_ref, target_ref, source_oid, target_oid, merge_base_oid, created_at)
SELECT r.repository_id, r.pull_request_id, r.version_id, r.author_account_id, r.author_subject,
	r.source_ref, r.target_ref, r.source_oid, r.target_oid, r.merge_base_oid, r.created_at
FROM margit_collaboration.pull_request_registrations r
LEFT JOIN margit_collaboration.pull_request_versions e
	ON e.repository_id = r.repository_id AND e.pull_request_id = r.pull_request_id AND e.id = r.expected_version_id
WHERE r.repository_id = $1 AND r.pull_request_id = $2 AND r.version_id = $3
	AND (r.expected_version_id IS NULL OR (e.source_ref = r.source_ref AND e.target_ref = r.target_ref))`

	endRegistration = `
UPDATE margit_collaboration.pull_request_registrations
SET state = $4
WHERE repository_id = $1 AND pull_request_id = $2 AND version_id = $3 AND state = 'pending'`
)
