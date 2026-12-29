package pulls

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
)

var (
	// ErrUnpublished means the same request started a registration with the
	// idempotency key, and no pull request or version has come from it.
	ErrUnpublished = errors.New("pulls: the registration isn't published")

	// ErrPublished means the idempotency key already has the result of the same
	// request, registered or not. Replay and StartRefresh return it.
	ErrPublished = errors.New("pulls: the request already has a result")

	// ErrNotPending means the attempt to register has ended, so nothing may be
	// sent to storage for it.
	ErrNotPending = errors.New("pulls: the registration isn't pending")

	// ErrOtherLogin means the sender isn't the recorded author, or is the same
	// account with another login. Storage would register other values.
	ErrOtherLogin = errors.New("pulls: another login started the registration")

	errRecorded = errors.New("pulls: the send already got its result")
)

const (
	statePending    = "pending"
	statePublished  = "published"
	stateRefused    = "refused"
	stateSuperseded = "superseded"
)

// Registration is an attempt to register a version in storage before the forge
// shows it. It holds what every send repeats. Nobody but the author may learn of
// it, not even its IDs.
// See docs/adr/0102-registration-manifest-cap.md.
type Registration struct {
	RepositoryID, PullRequestID string

	// ExpectedVersionID is the version that a refresh replaces, and "" for a
	// registration that opens the pull request.
	ExpectedVersionID string

	// Marker is the review marker that every send names.
	Marker string

	// State is pending or refused, or superseded if a close, a merge or another
	// refresh came before the publication.
	State string

	// Version is what storage registers. CreatedAt is when the attempt started.
	Version Version
}

// StartOpenRegistration commits a pending registration for a new pull request
// and its idempotency key, and returns it. If the same request did so before, it
// returns that registration as it is now, even if the OIDs, the marker or the
// login differ.
//
// It returns ErrConflict if the key was used for another request, and
// ErrPublished if it has a result. The caller has made the checks of Open. After
// any other error the registration may exist, and retrying with the same key is
// safe. If the schema doesn't match this build, it returns the errors of
// collabdb.Check.
func StartOpenRegistration(ctx context.Context, db *sql.DB, r OpenRequest, marker string) (Registration, error) {
	if err := r.check(); err != nil {
		return Registration{}, err
	}
	k := r.keyUse()
	return registrationIn(ctx, db, collabdb.Write, func(tx *sql.Tx) (Registration, error) {
		now := time.Now()
		err := k.startRegistration(ctx, tx, Registration{
			PullRequestID: newID(now), Marker: marker,
			Version: Version{
				ID: newID(now), Author: r.Opener, SourceRef: r.SourceRef, TargetRef: r.TargetRef,
				SourceOID: r.SourceOID, TargetOID: r.TargetOID, MergeBaseOID: r.MergeBaseOID,
			},
		})
		if err != nil {
			return Registration{}, err
		}
		return k.registration(ctx, tx)
	})
}

// LoadOpenRegistration returns what StartOpenRegistration would for a request
// that was made before, and otherwise ErrNotFound. It writes nothing and ignores
// the OIDs of r, so a retry works after a branch was deleted.
func LoadOpenRegistration(ctx context.Context, db *sql.DB, r OpenRequest) (Registration, error) {
	if err := r.check(); err != nil {
		return Registration{}, err
	}
	return registrationIn(ctx, db, collabdb.Read, func(tx *sql.Tx) (Registration, error) {
		return r.keyUse().registration(ctx, tx)
	})
}

// StartRefreshRegistration is StartOpenRegistration for a new version of a pull
// request. The refs are those of the expected version. If the key is unused, it
// returns the ErrNotFound, ErrClosed, ErrMerging, ErrMerged and ErrStale of
// Refresh.
//
// The registration blocks neither a close, a merge nor another refresh, so
// publication has to check the pull request again.
func StartRefreshRegistration(ctx context.Context, db *sql.DB, r RefreshRequest, marker string) (Registration, error) {
	if err := checkKey(r.IdempotencyKey); err != nil {
		return Registration{}, err
	}
	k := r.keyUse()
	return registrationIn(ctx, db, collabdb.Write, func(tx *sql.Tx) (Registration, error) {
		// The key comes last, as in StartRefresh.
		pr, stateErr := r.Version.open(ctx, tx)
		if stateErr == nil {
			err := k.startRegistration(ctx, tx, Registration{
				PullRequestID: pr.ID, ExpectedVersionID: pr.Version.ID, Marker: marker,
				Version: Version{
					ID: newID(time.Now()), Author: r.Author, SourceRef: pr.Version.SourceRef, TargetRef: pr.Version.TargetRef,
					SourceOID: r.SourceOID, TargetOID: r.TargetOID, MergeBaseOID: r.MergeBaseOID,
				},
			})
			if err != nil {
				return Registration{}, err
			}
		}
		reg, err := k.registration(ctx, tx)
		if stateErr != nil && errors.Is(err, ErrNotFound) {
			return Registration{}, stateErr
		}
		return reg, err
	})
}

// LoadRefreshRegistration is LoadOpenRegistration for StartRefreshRegistration.
// It works after the pull request was closed or refreshed.
func LoadRefreshRegistration(ctx context.Context, db *sql.DB, r RefreshRequest) (Registration, error) {
	if err := checkKey(r.IdempotencyKey); err != nil {
		return Registration{}, err
	}
	return registrationIn(ctx, db, collabdb.Read, func(tx *sql.Tx) (Registration, error) {
		return r.keyUse().registration(ctx, tx)
	})
}

// Send is one request to storage that registers a version. It is unresolved
// until RecordRefusal commits. Only StartSend makes a usable one, and its copies
// are the same send.
type Send struct {
	repositoryID, pullRequestID, versionID string

	// earlier tells whether another send was unresolved when this one was counted.
	earlier bool

	// recorded is a pointer so that copies share it. Otherwise each copy could
	// subtract the send once.
	recorded *atomic.Bool
}

// StartSend records that sender is about to send r to storage. The caller sends
// it only after StartSend returned without an error, and outside any
// transaction. It returns ErrNotPending if the attempt has ended or its version
// was published, and ErrOtherLogin if sender isn't the author in the database,
// whatever r says.
//
// It returns ErrSuperseded, and records nothing, if the pull request is closed or
// merged, or has another current version than a refresh replaces. The registration
// stays pending then, because storage can have it. While a merge of the pull
// request is pending, it records nothing either and returns ErrMerging.
//
// After any other error the send may be recorded. The caller must not make it,
// and it stays unresolved.
func StartSend(ctx context.Context, db *sql.DB, r Registration, sender Actor) (*Send, error) {
	s := &Send{repositoryID: r.RepositoryID, pullRequestID: r.PullRequestID, versionID: r.Version.ID, recorded: new(atomic.Bool)}
	err := collabdb.Write(ctx, db, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, addSend, r.RepositoryID, r.PullRequestID, r.Version.ID,
			sender.AccountID, []byte(sender.Subject)).Scan(&s.earlier)
		if !errors.Is(err, sql.ErrNoRows) {
			if err != nil {
				return fmt.Errorf("pulls: count a send: %w", err)
			}
			return nil
		}
		if err := sendable(ctx, tx, r, sender); err != nil {
			return err
		}

		// Of all that keeps a send from being counted, only a merge can end.
		return ErrMerging
	})
	if err != nil {
		return nil, err
	}
	return s, nil
}

// checkSend returns the error that StartSend would now, and counts nothing.
func checkSend(ctx context.Context, db *sql.DB, r Registration, sender Actor) error {
	return collabdb.Read(ctx, db, func(tx *sql.Tx) error { return sendable(ctx, tx, r, sender) })
}

func sendable(ctx context.Context, tx *sql.Tx, r Registration, sender Actor) error {
	var pending, superseded, open, author bool
	err := tx.QueryRowContext(ctx, selectSendable, r.RepositoryID, r.PullRequestID, r.Version.ID,
		sender.AccountID, []byte(sender.Subject)).Scan(&pending, &superseded, &open, &author)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return ErrNotPending
	case err != nil:
		return fmt.Errorf("pulls: read whether a send is allowed: %w", err)
	case !pending:
		return ErrNotPending
	case superseded:
		return ErrSuperseded
	case !open:
		return ErrMerging
	case !author:
		return ErrOtherLogin
	}
	return nil
}

// RecordRefusal records that this send provably registered nothing. Only the
// codes that Spec 13 lists for that prove it, or that nothing was sent. For any
// other answer, or a success, the caller records nothing, and the send keeps a
// refusal of another one from ending the attempt.
//
// final says that the refusal ends the attempt, as for a manifest that is too
// large. It ends only if it is pending and no other send is unresolved or
// registered the version. Without final it stays pending, as for a conflict that
// a retry can win.
//
// It returns the state that its own transaction left the attempt in. A counted
// send keeps every other one from ending the attempt as refused, so "refused"
// means that this send ended it.
//
// Only the first call on s or a copy of it has an effect, even if it fails. Its commit may have
// happened, and counting it twice could end the attempt while another send can
// still register the version. After an error the send at worst stays unresolved.
func (s *Send) RecordRefusal(ctx context.Context, db *sql.DB, final bool) (state string, err error) {
	if s.recorded.Swap(true) {
		return "", errRecorded
	}
	err = collabdb.Write(ctx, db, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, resolveSend, s.repositoryID, s.pullRequestID, s.versionID, final).Scan(&state)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("pulls: the registration of a send is gone: %w", collabdb.ErrInconsistent)
		}
		if err != nil {
			return fmt.Errorf("pulls: record a refusal: %w", err)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return state, nil
}

func (r OpenRequest) keyUse() keyUse {
	return keyUse{r.RepositoryID, r.Opener.AccountID, r.IdempotencyKey, r.digest()}
}

func (r RefreshRequest) keyUse() keyUse {
	return keyUse{r.Version.RepositoryID, r.Author.AccountID, r.IdempotencyKey, r.digest()}
}

// registrationIn returns the result of f only if the transaction of run, which
// is collabdb.Read or collabdb.Write, succeeds.
func registrationIn(ctx context.Context, db *sql.DB, run func(context.Context, *sql.DB, func(*sql.Tx) error) error, f func(*sql.Tx) (Registration, error)) (Registration, error) {
	var reg Registration
	err := run(ctx, db, func(tx *sql.Tx) error {
		var err error
		reg, err = f(tx)
		return err
	})
	if err != nil {
		return Registration{}, err
	}
	return reg, nil
}

// startRegistration inserts r under the key, or nothing if the key is taken.
func (k keyUse) startRegistration(ctx context.Context, tx *sql.Tx, r Registration) error {
	v := r.Version
	_, err := tx.ExecContext(ctx, insertRegistration, k.repositoryID, r.PullRequestID, v.ID, k.accountID, k.key, k.digest,
		[]byte(v.Author.Subject), []byte(v.SourceRef), []byte(v.TargetRef), v.SourceOID, v.TargetOID, v.MergeBaseOID,
		sql.NullString{String: r.ExpectedVersionID, Valid: r.ExpectedVersionID != ""}, r.Marker)
	if err != nil {
		return fmt.Errorf("pulls: start registration: %w", err)
	}
	return nil
}

// registration returns the registration that the key started. Its errors are
// those of result, and ErrPublished.
func (k keyUse) registration(ctx context.Context, tx *sql.Tx) (Registration, error) {
	_, err := k.result(ctx, tx)
	if err == nil {
		return Registration{}, ErrPublished
	}
	if !errors.Is(err, ErrUnpublished) {
		return Registration{}, err
	}
	r := Registration{RepositoryID: k.repositoryID}
	v := &r.Version
	err = tx.QueryRowContext(ctx, selectRegistration, k.repositoryID, k.accountID, k.key).Scan(
		&r.PullRequestID, &r.ExpectedVersionID, &r.Marker, &r.State,
		&v.ID, &v.Author.AccountID, &v.Author.Subject, &v.SourceRef, &v.TargetRef,
		&v.SourceOID, &v.TargetOID, &v.MergeBaseOID, &v.CreatedAt)
	if err != nil {
		return Registration{}, fmt.Errorf("pulls: read registration: %w", err)
	}

	// Another pod can publish between the two reads.
	if r.State == statePublished {
		return Registration{}, ErrPublished
	}
	return r, nil
}

func update(ctx context.Context, tx *sql.Tx, query string, args ...any) (int64, error) {
	res, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, fmt.Errorf("pulls: change a registration: %w", err)
	}
	return res.RowsAffected()
}

// insertRegistration inserts both rows, or none if the key is taken. The comment
// on insertPull describes concurrent requests with one key.
const insertRegistration = `
WITH claimed AS (
	INSERT INTO margit_collaboration.idempotency_keys
		(repository_id, registration_pull_request_id, registration_version_id, account_id, idempotency_key, request_digest)
	VALUES ($1, $2, $3, $4, $5, $6)
	ON CONFLICT (repository_id, account_id, idempotency_key) DO NOTHING
	RETURNING repository_id, registration_pull_request_id, registration_version_id, account_id
)
INSERT INTO margit_collaboration.pull_request_registrations
	(repository_id, pull_request_id, version_id, author_account_id, author_subject,
	 source_ref, target_ref, source_oid, target_oid, merge_base_oid, expected_version_id, marker)
SELECT repository_id, registration_pull_request_id, registration_version_id, account_id, $7::bytea,
	$8::bytea, $9::bytea, $10::text, $11::text, $12::text, $13::text, $14::text
FROM claimed`

const selectRegistration = `
SELECT r.pull_request_id, coalesce(r.expected_version_id, ''), r.marker, r.state,
	r.version_id, r.author_account_id, r.author_subject, r.source_ref, r.target_ref,
	r.source_oid, r.target_oid, r.merge_base_oid, r.created_at
FROM margit_collaboration.idempotency_keys k
JOIN margit_collaboration.pull_request_registrations r
	ON r.repository_id = k.repository_id AND r.pull_request_id = k.registration_pull_request_id
	AND r.version_id = k.registration_version_id
WHERE k.repository_id = $1 AND k.account_id = $2 AND k.idempotency_key = $3`

// addSend and resolveSend lock the row. PostgreSQL makes the second of two
// concurrent updates wait and then evaluate the row that the first committed. So
// either the send is counted before a refusal, which then can't end the attempt,
// or the attempt has ended and the send isn't counted. Of two sends, the second one
// sees that the first is unresolved.
const (
	addSend = `
UPDATE margit_collaboration.pull_request_registrations r
SET unresolved_sends = r.unresolved_sends + 1
WHERE r.repository_id = $1 AND r.pull_request_id = $2 AND r.version_id = $3 AND r.state = 'pending'
	AND r.author_account_id = $4 AND r.author_subject = $5 AND ` + publishable + `
RETURNING r.unresolved_sends > 1`

	// publishable tells whether the pull request of the registration r allows its
	// publication now. It takes no lock, so publishCurrent checks the same again.
	publishable = `(r.expected_version_id IS NULL OR EXISTS (
	SELECT FROM margit_collaboration.pull_requests p
	WHERE p.repository_id = r.repository_id AND p.id = r.pull_request_id
		AND p.current_version_id = r.expected_version_id AND p.state = 'open'))`

	// unpublishable tells whether the pull request of the registration r can never
	// allow its publication. A closed or merged pull request never opens again, and a
	// replaced version never becomes current again.
	unpublishable = `(r.expected_version_id IS NOT NULL AND NOT EXISTS (
	SELECT FROM margit_collaboration.pull_requests p
	WHERE p.repository_id = r.repository_id AND p.id = r.pull_request_id
		AND p.current_version_id = r.expected_version_id AND p.state IN ('open', 'merging')))`

	// selectSendable reads the conditions of addSend. The author never changes, and
	// an attempt that has ended or is superseded stays so. So reading why addSend
	// changed nothing afterwards is safe, except that a pending merge can have ended
	// in between.
	selectSendable = `
SELECT r.state = 'pending', ` + unpublishable + `, ` + publishable + `, r.author_account_id = $4 AND r.author_subject = $5
FROM margit_collaboration.pull_request_registrations r
WHERE r.repository_id = $1 AND r.pull_request_id = $2 AND r.version_id = $3`

	// A send that registered the version is never subtracted, so the count can't
	// reach 0 after one.
	resolveSend = `
UPDATE margit_collaboration.pull_request_registrations
SET unresolved_sends = unresolved_sends - 1,
	state = CASE WHEN $4::boolean AND state = 'pending' AND unresolved_sends = 1 THEN 'refused' ELSE state END
WHERE repository_id = $1 AND pull_request_id = $2 AND version_id = $3
RETURNING state`
)
