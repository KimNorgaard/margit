package pulls

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

// recordTimeout bounds the transaction that records a refusal after the caller
// has gone.
const recordTimeout = 10 * time.Second

// Dispatcher registers in storage what StartOpenRegistration or
// StartRefreshRegistration recorded, and publishes it. It belongs to one request
// of one person, because it holds their credentials.
type Dispatcher struct {
	// Storage has the token of the person who makes the request, and an https URL.
	// With Sessions, the token only reads and is used only to look a registration up.
	Storage *client.Client

	// Sessions sends the registration for the browser session with SessionID and
	// SessionDigest, which has to be of the same login as the token of Storage. It is
	// nil for a person with a token that can write.
	Sessions                 *client.Sessions
	SessionID, SessionDigest string

	// Credential is the forge's own, as for client.GetRegistration. Without it, Open
	// and Refresh only read what became of the attempt.
	Credential string

	// Org and Repo are the repository's name, which a publication stores.
	Org, Repo string

	// CheckWrite asks storage again whether the person may write to the
	// repository, and that Org and Repo still lead to the same ID. It runs after
	// storage has answered with the registration and before the publication.
	CheckWrite func(context.Context) error
}

// Open registers and publishes the pull request that StartOpenRegistration
// recorded for r, and returns what PublishOpen does. It starts no registration,
// and returns ErrNotFound if the account hasn't used the key in the repository.
// The caller has made the checks of PublishOpen for this request, and r.Opener is
// the login that d.Storage acts as.
//
// If the same request already has a result, Open returns it without asking
// storage, even if the request was made without registration. So success alone
// proves neither that storage has the registration nor that approvals of the pull
// request can count as independent review.
//
// If an earlier send can have registered the version, Open looks it up first and
// sends it again only if storage doesn't have it. That includes every send that
// another pod recorded before Open recorded its own. It sends at most once.
//
// These errors tell what became of the attempt:
//
//   - ErrUnpublished: this request left it pending, and the same request can be
//     tried again. The error also wraps that of the client.
//   - ErrNotPending: storage refused it and no other send can register it. A new
//     attempt needs a new key. The error wraps that of the client only for the
//     request that ended the attempt.
//   - ErrOtherLogin: storage doesn't have it, and only the recorded login can send
//     it. The attempt was still pending after storage said so.
//   - ErrMismatch: the recorded values can't be those of a registration, as for a
//     new version of a pull request that was opened without one.
//
// If several registrations claim to have opened the pull request of a new version, the
// error is none of these, except for the ErrSuperseded of Refresh. Nothing is sent, and
// the attempt stays pending.
//
// An error of CheckWrite is returned as it is, and leaves the attempt pending.
// Whatever the error, the caller must never open the pull request without
// registration instead, because storage can have the registration.
//
// Without d.Credential, Open calls neither storage nor CheckWrite and writes
// nothing. It returns ErrUnpublished for every pending attempt, also in place of
// ErrOtherLogin and ErrMismatch.
//
// The errors of the client hold no credential. Open sets no deadline for storage,
// which can take minutes, so ctx has to have one.
func (d Dispatcher) Open(ctx context.Context, db *sql.DB, r OpenRequest) (PullRequest, error) {
	if err := r.check(); err != nil {
		return PullRequest{}, err
	}
	if d.Credential == "" {
		return r.keyUse().outcome(ctx, db, "", func(tx *sql.Tx) (PullRequest, error) { return byKey(ctx, tx, r) })
	}
	return d.dispatch(ctx, db, r.keyUse(), r.Opener, func(got storageapiv1.Registration) (PullRequest, error) {
		return PublishOpen(ctx, db, r, Publication{got, d.Org, d.Repo})
	})
}

// Refresh is Open for StartRefreshRegistration and PublishRefresh. It also
// returns ErrSuperseded, after which no retry can succeed. If a close, a merge or
// another refresh came first, it sends nothing, and only looks up an earlier send.
// If one commits during a request to storage that fails or finds nothing, Refresh
// returns ErrSuperseded in place of ErrUnpublished or ErrOtherLogin. The attempt
// then stays pending with its unresolved sends, because storage can have the
// registration. If several registrations claim to have opened the pull request, it
// returns ErrSuperseded in the same way, but without the lookup.
// Without d.Credential, a close, a merge or another refresh also gives
// ErrSuperseded and leaves the attempt pending.
//
// If a pending merge of the pull request stops the send or the publication, Refresh
// returns ErrMerging and leaves the attempt pending, and a retry continues it if the
// merge is canceled. A merge that is reserved during a send doesn't change what a
// failure of that send means, so the error is then ErrUnpublished or ErrNotPending
// as above. Without d.Credential a pending merge gives ErrUnpublished, as for every
// attempt that can still be published.
func (d Dispatcher) Refresh(ctx context.Context, db *sql.DB, r RefreshRequest) (PullRequest, error) {
	if err := checkKey(r.IdempotencyKey); err != nil {
		return PullRequest{}, err
	}
	outcome := func() (PullRequest, error) {
		return r.keyUse().outcome(ctx, db, r.Version.VersionID, func(tx *sql.Tx) (PullRequest, error) { return r.recorded(ctx, tx) })
	}
	if d.Credential == "" {
		return outcome()
	}
	pr, err := d.dispatch(ctx, db, r.keyUse(), r.Author, func(got storageapiv1.Registration) (PullRequest, error) {
		return PublishRefresh(ctx, db, r, Publication{got, d.Org, d.Repo})
	})
	if errors.Is(err, ErrUnpublished) || errors.Is(err, errInconsistent) {
		// If this read fails, a retry makes it again. Contradicting openings can't make
		// a superseded version publishable, so they don't hide that answer either.
		if _, outcomeErr := outcome(); errors.Is(outcomeErr, ErrSuperseded) {
			return PullRequest{}, ErrSuperseded
		}
	}
	return pr, err
}

// outcome returns what result reads if the attempt of k was published, and
// otherwise ErrNotPending, ErrSuperseded or ErrUnpublished. expectedVersionID is
// the version that a refresh replaces, and "" to open.
//
// It reads only columns that docs/deployment.md grants to a forge without the
// credential.
func (k keyUse) outcome(ctx context.Context, db *sql.DB, expectedVersionID string, result func(*sql.Tx) (PullRequest, error)) (PullRequest, error) {
	var pr PullRequest
	err := collabdb.Read(ctx, db, func(tx *sql.Tx) error {
		var (
			state    string
			replaced bool
		)
		err := tx.QueryRowContext(ctx, selectOutcome, k.repositoryID, k.accountID, k.key, expectedVersionID).Scan(&state, &replaced)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("pulls: read the outcome of a registration: %w", err)
		}

		// The result comes second, so it includes a publication between the two reads.
		// It also checks that the key belongs to this request.
		pr, err = result(tx)
		switch {
		case !errors.Is(err, ErrUnpublished):
			return err
		case state == stateRefused:
			return ErrNotPending
		case state == stateSuperseded || replaced:
			return ErrSuperseded
		}
		return err
	})
	if err != nil {
		return PullRequest{}, err
	}
	return pr, nil
}

// selectOutcome reads the state and the pull request in one statement, because a
// publication changes both. A closed or merged pull request never opens again and a
// replaced version never becomes current again, so a pending refresh that finds any
// of them can never be published. A merging pull request can open again.
const selectOutcome = `
SELECT r.state, $4::text <> '' AND NOT EXISTS (
	SELECT FROM margit_collaboration.pull_requests p
	WHERE p.repository_id = r.repository_id AND p.id = r.pull_request_id
		AND p.current_version_id = $4::text AND p.state IN ('open', 'merging'))
FROM margit_collaboration.idempotency_keys k
JOIN margit_collaboration.pull_request_registrations r
	ON r.repository_id = k.repository_id AND r.pull_request_id = k.registration_pull_request_id
	AND r.version_id = k.registration_version_id
WHERE k.repository_id = $1 AND k.account_id = $2 AND k.idempotency_key = $3`

func (d Dispatcher) dispatch(ctx context.Context, db *sql.DB, k keyUse, sender Actor, publish func(storageapiv1.Registration) (PullRequest, error)) (PullRequest, error) {
	// An attempt never becomes pending again. Publishing one that has ended only
	// reads its result and ignores storage's answer.
	ended := func() (PullRequest, error) { return publish(storageapiv1.Registration{}) }

	a, err := k.pending(ctx, db)
	if errors.Is(err, ErrPublished) || err == nil && a.reg.State != statePending {
		return ended()
	}
	if err != nil {
		return PullRequest{}, err
	}
	s, err := d.prepare(ctx, db, a, sender)
	if errors.Is(err, ErrNotPending) {
		return ended()
	}
	if err != nil {
		return PullRequest{}, err
	}
	if s != nil {
		if err := d.send(ctx, a.reg, a.want); err != nil {
			state, recordErr := s.settle(ctx, db, err)
			switch {
			case recordErr != nil:
				return PullRequest{}, recordErr
			case state == statePending:
				return PullRequest{}, fmt.Errorf("%w: %w", ErrUnpublished, err)
			case state == stateRefused:
				return PullRequest{}, fmt.Errorf("%w: %w", ErrNotPending, err)
			}
			return ended()
		}
	}

	if err := d.CheckWrite(ctx); err != nil {
		return PullRequest{}, err
	}

	// The client returns no error only for an answer with every value of a.want.
	return publish(a.want)
}

// prepare counts a send, and then looks the registration up if an earlier send can
// have made it. s is nil if storage has it, and the caller otherwise has to make
// the send. Its errors are those of StartSend, and ErrUnpublished.
//
// Counting comes first, so of two pods that send at once, the later one sees the
// send of the other and looks it up.
func (d Dispatcher) prepare(ctx context.Context, db *sql.DB, a pendingAttempt, sender Actor) (s *Send, err error) {
	s, startErr := StartSend(ctx, db, a.reg, sender)
	switch {
	case startErr == nil && !s.earlier:
		return s, nil
	case startErr == nil:
	case !a.sent || !errors.Is(startErr, ErrOtherLogin) && !errors.Is(startErr, ErrSuperseded):
		return nil, startErr
	}

	found, err := d.lookup(ctx, a.want)
	if err != nil {
		err = fmt.Errorf("%w: %w", ErrUnpublished, err)
	}
	if s == nil {
		if err == nil && !found && errors.Is(startErr, ErrOtherLogin) {
			// The attempt can have ended, or been superseded, during the lookup. The
			// recorded login can't finish it then either.
			if err := checkSend(ctx, db, a.reg, sender); err != nil {
				return nil, err
			}
		}

		// This request may not send. Without proof that storage has the registration,
		// it stays pending, but after a close or another refresh the answer is certain.
		if found || err != nil && !errors.Is(startErr, ErrSuperseded) {
			return nil, err
		}
		return nil, startErr
	}
	if err == nil && !found {
		// The attempt can have ended, or been superseded, during the lookup.
		if err = checkSend(ctx, db, a.reg, sender); err == nil {
			return s, nil
		}
	}

	// The send is never made, so it must not stay counted.
	if _, recordErr := s.record(ctx, db, false); recordErr != nil {
		return nil, recordErr
	}
	return nil, err
}

// lookup reports whether storage has the registration want. That it doesn't have
// it proves nothing about a send that is unresolved.
func (d Dispatcher) lookup(ctx context.Context, want storageapiv1.Registration) (bool, error) {
	err := d.Storage.GetRegistration(ctx, d.Org, d.Repo, d.Credential, want)
	if e, ok := errors.AsType[*client.Error](err); ok && e.Code == client.CodeNotRegistered {
		return false, nil
	}
	return err == nil, err
}

func (d Dispatcher) send(ctx context.Context, reg Registration, want storageapiv1.Registration) error {
	if d.Sessions != nil {
		by := client.SessionRegistration{ID: d.SessionID, Digest: d.SessionDigest, Org: d.Org, Repo: d.Repo, Credential: d.Credential}
		if reg.ExpectedVersionID == "" {
			return d.Sessions.RegisterPullRequest(ctx, by, want)
		}
		return d.Sessions.RegisterVersion(ctx, by, want)
	}
	if reg.ExpectedVersionID == "" {
		return d.Storage.RegisterPullRequest(ctx, d.Org, d.Repo, d.Credential, want)
	}
	return d.Storage.RegisterVersion(ctx, d.Org, d.Repo, d.Credential, want)
}

// settle records what sendErr, the client's error for s, proves, and returns the
// state of RecordRefusal. For an unknown outcome it records nothing and returns
// pending.
func (s *Send) settle(ctx context.Context, db *sql.DB, sendErr error) (state string, err error) {
	refused, final := sendRefused(sendErr)
	if !refused {
		return statePending, nil
	}
	return s.record(ctx, db, final)
}

// record is RecordRefusal even if the caller has gone. Without the record, the
// send would keep every later refusal from ending the attempt.
func (s *Send) record(ctx context.Context, db *sql.DB, final bool) (state string, err error) {
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
	defer cancel()
	return s.RecordRefusal(recordCtx, db, final)
}

// sendRefused tells what the client's error for a send proves. refused means that
// the send registered nothing, and final that the refusal ends the attempt if no
// other send can register the version
// (docs/adr/0102-registration-manifest-cap.md).
func sendRefused(err error) (refused, final bool) {
	if errors.Is(err, client.ErrOutcomeUnknown) {
		return false, false
	}
	e, ok := errors.AsType[*client.Error](err)
	if !ok {
		return true, false // Nothing was sent.
	}
	switch e.Code {
	case client.CodeRegistrationRefused, client.CodeManifestTooLarge:
		return true, true
	case client.CodeRegistrationConflict, client.CodeRegistrationMismatch, client.CodeNotRegistered:
		return true, false
	}
	return false, false
}

// pendingAttempt is what pending read. If reg is pending, want is what storage has
// to answer for it, and sent tells whether an earlier send can have registered it.
type pendingAttempt struct {
	reg  Registration
	want storageapiv1.Registration
	sent bool
}

// pending returns the attempt of k. Its errors are those of registration and
// wanted.
func (k keyUse) pending(ctx context.Context, db *sql.DB) (a pendingAttempt, err error) {
	err = collabdb.Read(ctx, db, func(tx *sql.Tx) error {
		var err error
		a.reg, err = k.registration(ctx, tx)
		if err != nil || a.reg.State != statePending {
			return err
		}
		if a.want, err = a.reg.wanted(ctx, tx); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, selectSent, a.reg.RepositoryID, a.reg.PullRequestID, a.reg.Version.ID).Scan(&a.sent); err != nil {
			return fmt.Errorf("pulls: read the sends of a registration: %w", err)
		}
		return nil
	})
	return a, err
}

const selectSent = `
SELECT unresolved_sends > 0
FROM margit_collaboration.pull_request_registrations
WHERE repository_id = $1 AND pull_request_id = $2 AND version_id = $3`
