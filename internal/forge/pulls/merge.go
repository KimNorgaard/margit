package pulls

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
	margitv1 "github.com/KimNorgaard/margit/pkg/api/margit/v1"
	"github.com/KimNorgaard/margit/pkg/api/reviewdigest"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

var (
	// ErrUnregistered means the version was published without a registration in
	// storage, which refuses to merge it.
	ErrUnregistered = errors.New("pulls: the version isn't registered")

	// ErrBindingTooLarge means storage would refuse the values of the merge, and
	// also their cancellation.
	ErrBindingTooLarge = errors.New("pulls: the merge binding is too large")
)

// maxBinding is the limit of an encoded MergeBinding in
// docs/adr/0089-review-index.md#nodes-and-records.
const maxBinding = 3584

// MergeRequest is the input of ReserveMerge. The version and the key come from
// the caller's request, the repository ID and the actor from storage's answers,
// and the client ID from the forge's own credential.
type MergeRequest struct {
	Version        VersionRef // the version the caller expects to be current
	Actor          Actor
	IdempotencyKey string // 1 to 255 visible ASCII characters

	// Org and Repo name the repository in storage's paths.
	Org, Repo     string
	ForgeClientID string

	// browser is true for a merge from the web UI. A person has to confirm it on
	// storage's page, so the forge never sends it.
	browser bool
}

// MergeOperation is a merge that the forge reserved. Storage alone decides
// whether it happens.
type MergeOperation struct {
	Org, Repo string

	// Binding is what a merge, its cancellation and their receipt have to hold.
	Binding  storageapiv1.MergeBinding
	Deadline time.Time

	// State is pending until storage's receipt is recorded, and then the outcome in
	// that receipt.
	State string
}

// ReserveMerge changes an open pull request to merging and records a pending
// merge of its current version, or does neither. Nothing can close or refresh the
// pull request, or reserve another merge of it, until the operation is settled. It
// sends nothing to storage.
//
// It returns ErrNotFound if the pull request or version isn't in the repository,
// ErrClosed, ErrMerged or ErrMerging if the pull request is in that state,
// ErrStale if it has another current version, ErrUnregistered if storage has no
// registration of the version, and ErrBindingTooLarge.
//
// On every request, retries included, the caller authenticates the person, checks
// write access and then the WriteIntent of an API request. Unless the key already
// has a reservation, the caller also gets the registration from storage again, with
// the marker that the forge recorded for it. A restore makes storage refuse that,
// and the merge must then not be reserved, because storage would refuse its
// cancellation too (docs/adr/0099-forge-writes-after-restore.md#merge).
//
// The idempotency key belongs to the actor's account and the repository, and the
// other operations of this package use the same keys. A retry for the same version
// returns the recorded operation as it is now, settled or not, even if the login,
// the names or the client ID differ. It never reserves again. Any other use of the
// key returns ErrConflict, before the errors above, and changes nothing.
//
// After any other error the merge may be reserved, because the reply to the commit
// can be lost. Retrying with the same key is safe. If the schema doesn't match
// this build, it returns the errors of collabdb.Check.
func ReserveMerge(ctx context.Context, db *sql.DB, r MergeRequest) (MergeOperation, error) {
	op, _, err := r.reserve(ctx, db)
	return op, err
}

// reserve is ReserveMerge. fresh reports whether this call made the reservation, and
// no other call for the operation ever gets it. Only then may the caller send the
// merge to storage.
func (r MergeRequest) reserve(ctx context.Context, db *sql.DB) (op MergeOperation, fresh bool, err error) {
	if err := checkKey(r.IdempotencyKey); err != nil {
		return MergeOperation{}, false, err
	}
	err = collabdb.Write(ctx, db, func(tx *sql.Tx) error {
		v := r.Version

		// A canceled merge opens the pull request at the same version again. Without
		// the lock, that could happen after the key was read, and a retry would then
		// reserve a second operation that its key doesn't name.
		locked, err := v.lock(ctx, tx)
		if err != nil {
			return err
		}
		if op, err = r.recorded(ctx, tx); !errors.Is(err, ErrNotFound) {
			return err
		}

		// The first publication can commit after the lock found no row. The pull
		// request is visible then, but nothing keeps the key from being used.
		if !locked {
			return ErrNotFound
		}

		b, err := r.binding(ctx, tx)
		if err != nil {
			return err
		}
		k := r.keyUse()
		_, err = tx.ExecContext(ctx, reserveMerge, v.RepositoryID, v.PullRequestID, v.VersionID,
			b.GetOperationId(), r.Org, r.Repo, b.GetRequestDigest(), b.GetMarker(), b.GetForgeClientId(),
			b.GetSourceRef(), b.GetTargetRef(), b.GetSourceOid(), b.GetTargetOid(), b.GetMergeBase(),
			b.GetActorAccountId(), []byte(b.GetActorSubject()), k.key, k.digest)
		if err != nil {
			return fmt.Errorf("pulls: reserve merge: %w", err)
		}

		// If another request took the key in the meantime, this is ErrConflict, which
		// rolls the reservation back.
		op, err = r.recorded(ctx, tx)
		if err == nil && op.Binding.OperationId != b.GetOperationId() {
			return fmt.Errorf("pulls: the idempotency key names another merge operation: %w", collabdb.ErrInconsistent)
		}
		fresh = err == nil
		return err
	})
	if err != nil {
		return MergeOperation{}, false, err
	}
	return op, fresh, nil
}

// binding returns the binding of a new operation. The caller has locked the pull
// request, so it stays open at the version until the transaction ends. A version
// and its published registration never change.
func (r MergeRequest) binding(ctx context.Context, tx *sql.Tx) (*margitv1.MergeBinding, error) {
	pr, reg, err := r.Version.registered(ctx, tx)
	if err != nil {
		return nil, err
	}
	b := &margitv1.MergeBinding{
		OperationId: newID(time.Now()), Marker: reg.Marker, ForgeClientId: r.ForgeClientID,
		RepoId: pr.RepositoryID, PullRequestId: pr.ID, VersionId: pr.Version.ID,
		SourceRef: []byte(pr.Version.SourceRef), TargetRef: []byte(pr.Version.TargetRef),
		SourceOid: pr.Version.SourceOID, TargetOid: pr.Version.TargetOID, MergeBase: pr.Version.MergeBaseOID,
		ActorAccountId: r.Actor.AccountID, ActorSubject: r.Actor.Subject,
	}
	b.RequestDigest = reviewdigest.Merge(b)
	return b, checkBinding(b)
}

// registered returns the pull request, which is open at v, and the registration that
// v was published with. Its errors are those of open, and ErrUnregistered.
//
// The registration of an automatic version has no ExpectedVersionID, and its marker
// is that of the opening. A repository never gets another marker that storage takes
// (docs/adr/0087-review-storage.md#marker), so the role needs no access to the
// requests for automatic versions.
func (v VersionRef) registered(ctx context.Context, tx *sql.Tx) (PullRequest, Registration, error) {
	pr, err := v.open(ctx, tx)
	if err != nil {
		return PullRequest{}, Registration{}, err
	}
	reg := Registration{RepositoryID: pr.RepositoryID, PullRequestID: pr.ID, State: statePublished, Version: pr.Version}
	if pr.Version.automatic {
		err = tx.QueryRowContext(ctx, selectOpeningMarker, pr.RepositoryID, pr.ID).Scan(&reg.Marker)
		if errors.Is(err, sql.ErrNoRows) {
			return PullRequest{}, Registration{}, errInconsistent
		}
	} else {
		err = tx.QueryRowContext(ctx, selectPublication, pr.RepositoryID, pr.ID, pr.Version.ID).Scan(&reg.Marker, &reg.ExpectedVersionID)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return PullRequest{}, Registration{}, ErrUnregistered
	}
	if err != nil {
		return PullRequest{}, Registration{}, fmt.Errorf("pulls: read the registration of a version: %w", err)
	}
	return pr, reg, nil
}

func checkBinding(b *margitv1.MergeBinding) error {
	if proto.Size(b) > maxBinding {
		return ErrBindingTooLarge
	}
	return nil
}

// recorded returns the operation that r's idempotency key names. Its errors are
// ErrNotFound and ErrConflict of keyUse.result.
func (r MergeRequest) recorded(ctx context.Context, tx *sql.Tx) (MergeOperation, error) {
	k := r.keyUse()

	// The digest shows that the key belongs to a merge, whose key has no result of
	// its own.
	if _, err := k.result(ctx, tx); err != nil && !errors.Is(err, ErrUnpublished) {
		return MergeOperation{}, err
	}
	return scanMerge(tx.QueryRowContext(ctx, selectMerge, k.repositoryID, k.accountID, k.key))
}

// scanMerge reads a row of mergeColumns. Its error wraps sql.ErrNoRows if there is
// none.
func scanMerge(row interface{ Scan(dest ...any) error }) (MergeOperation, error) {
	var (
		op     MergeOperation
		digest []byte
	)
	b := &op.Binding
	err := row.Scan(
		&op.Org, &op.Repo, &op.Deadline, &op.State,
		&b.RepositoryId, &b.OperationId, &digest, &b.Marker, &b.ForgeClientId, &b.PullRequestId, &b.VersionId,
		&b.SourceRefRaw, &b.TargetRefRaw, &b.SourceOid, &b.TargetOid, &b.MergeBase, &b.ActorAccountId, &b.ActorSubject)
	if err != nil {
		return MergeOperation{}, fmt.Errorf("pulls: read merge operation: %w", err)
	}
	b.RequestDigest = hex.EncodeToString(digest)
	return op, nil
}

func (r MergeRequest) keyUse() keyUse {
	return keyUse{r.Version.RepositoryID, r.Actor.AccountID, r.IdempotencyKey, r.digest()}
}

// digest is that of the idempotency key, not the request digest in the binding. Its
// kind keeps the API and the web UI from continuing each other's merges
// (docs/adr/0113-browser-merge-handoff.md#merges-that-the-forge-api-reserved).
func (r MergeRequest) digest() []byte {
	kind := "merge"
	if r.browser {
		kind = "browser-merge"
	}
	return digestOf(kind, r.Version.PullRequestID, r.Version.VersionID)
}

// lock locks the pull request of v and reports whether there is one. It ignores the
// version.
func (v VersionRef) lock(ctx context.Context, tx *sql.Tx) (bool, error) {
	res, err := tx.ExecContext(ctx, lockPull, v.RepositoryID, v.PullRequestID)
	if err != nil {
		return false, fmt.Errorf("pulls: lock pull request: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("pulls: count locked pull requests: %w", err)
	}
	return n == 1, nil
}

// lockPull makes a close, a refresh, a publication, another reservation and a
// settlement wait. A stronger lock would also block the foreign key checks of a
// comment, which can hold the idempotency key that the reservation waits for.
const lockPull = `
SELECT FROM margit_collaboration.pull_requests
WHERE repository_id = $1 AND id = $2
FOR NO KEY UPDATE`

const selectPublication = `
SELECT marker, coalesce(expected_version_id, '') FROM margit_collaboration.pull_request_registrations
WHERE repository_id = $1 AND pull_request_id = $2 AND version_id = $3 AND state = 'published'`

// selectOpeningMarker returns no row if several published registrations claim to have
// opened the pull request, because nothing tells which of them did.
const selectOpeningMarker = `
SELECT min(marker) FROM margit_collaboration.pull_request_registrations
WHERE repository_id = $1 AND pull_request_id = $2 AND expected_version_id IS NULL AND state = 'published'
HAVING count(*) = 1`

// mergeWindow is the time from a reservation to its deadline.
const mergeWindow = `interval '15 minutes'`

// reserveMerge changes the pull request and inserts the operation and its key. If
// only the key is taken, the caller rolls back. The deadline counts from the
// statement, because now() is from before the wait for the lock.
const reserveMerge = `
WITH reserved AS (
	UPDATE margit_collaboration.pull_requests
	SET state = 'merging'
	WHERE repository_id = $1 AND id = $2 AND current_version_id = $3 AND state = 'open'
	RETURNING repository_id, id, current_version_id
), inserted AS (
	INSERT INTO margit_collaboration.merge_operations
		(repository_id, pull_request_id, version_id, operation_id, org, repo, request_digest, marker, forge_client_id,
		 source_ref, target_ref, source_oid, target_oid, merge_base_oid, actor_account_id, actor_subject, deadline)
	SELECT repository_id, id, current_version_id, $4::text, $5::text, $6::text, $7::bytea, $8::text, $9::text,
		$10::bytea, $11::bytea, $12::text, $13::text, $14::text, $15::text, $16::bytea,
		clock_timestamp() + ` + mergeWindow + `
	FROM reserved
	RETURNING repository_id, operation_id, actor_account_id
)
INSERT INTO margit_collaboration.idempotency_keys
	(repository_id, merge_operation_id, account_id, idempotency_key, request_digest)
SELECT repository_id, operation_id, actor_account_id, $17::text, $18::bytea FROM inserted
ON CONFLICT (repository_id, account_id, idempotency_key) DO NOTHING`

const mergeColumns = `
SELECT m.org, m.repo, m.deadline, m.state,
	m.repository_id, m.operation_id, m.request_digest, m.marker, m.forge_client_id, m.pull_request_id, m.version_id,
	m.source_ref, m.target_ref, m.source_oid, m.target_oid, m.merge_base_oid, m.actor_account_id, m.actor_subject`

const selectMerge = mergeColumns + `
FROM margit_collaboration.idempotency_keys k
JOIN margit_collaboration.merge_operations m
	ON m.repository_id = k.repository_id AND m.operation_id = k.merge_operation_id
WHERE k.repository_id = $1 AND k.account_id = $2 AND k.idempotency_key = $3`
