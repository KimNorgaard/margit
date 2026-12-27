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
	Storage *client.Client

	// Credential is the forge's own, as for client.GetRegistration.
	Credential string

	Org, Repo string

	// CheckWrite asks storage again whether the person may write to the
	// repository, and that its name still leads to the same ID. It runs after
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
// sends it again only if storage doesn't have it. It sends at most once.
//
// These errors tell what became of the attempt:
//
//   - ErrUnpublished: this request left it pending, and the same request can be
//     tried again. The error also wraps that of the client.
//   - ErrNotPending: storage refused it and no other send can register it. A new
//     attempt needs a new key. The error wraps that of the client only for the
//     request that ended the attempt.
//   - ErrOtherLogin: storage doesn't have it, and only the recorded login can send
//     it.
//   - ErrMismatch: the recorded values can't be those of a registration, as for a
//     new version of a pull request that was opened without one.
//
// An error of CheckWrite is returned as it is, and leaves the attempt pending.
// Whatever the error, the caller must never open the pull request without
// registration instead, because storage can have the registration.
//
// The errors of the client hold no credential. Open sets no deadline for storage,
// which can take minutes, so ctx has to have one.
func (d Dispatcher) Open(ctx context.Context, db *sql.DB, r OpenRequest) (PullRequest, error) {
	if err := r.check(); err != nil {
		return PullRequest{}, err
	}
	return d.dispatch(ctx, db, r.keyUse(), r.Opener, func(got storageapiv1.Registration) (PullRequest, error) {
		return PublishOpen(ctx, db, r, got)
	})
}

// Refresh is Open for StartRefreshRegistration and PublishRefresh. It also
// returns ErrSuperseded, after which no retry can succeed.
func (d Dispatcher) Refresh(ctx context.Context, db *sql.DB, r RefreshRequest) (PullRequest, error) {
	if err := checkKey(r.IdempotencyKey); err != nil {
		return PullRequest{}, err
	}
	return d.dispatch(ctx, db, r.keyUse(), r.Author, func(got storageapiv1.Registration) (PullRequest, error) {
		return PublishRefresh(ctx, db, r, got)
	})
}

func (d Dispatcher) dispatch(ctx context.Context, db *sql.DB, k keyUse, sender Actor, publish func(storageapiv1.Registration) (PullRequest, error)) (PullRequest, error) {
	// An attempt never becomes pending again. Publishing one that has ended only
	// reads its result and ignores storage's answer.
	ended := func() (PullRequest, error) { return publish(storageapiv1.Registration{}) }

	reg, want, sent, err := k.pending(ctx, db)
	if errors.Is(err, ErrPublished) || err == nil && reg.State != statePending {
		return ended()
	}
	if err != nil {
		return PullRequest{}, err
	}

	found := false
	if sent {
		found, err = d.lookup(ctx, want)
		if err != nil {
			return PullRequest{}, fmt.Errorf("%w: %w", ErrUnpublished, err)
		}
	}
	if !found {
		s, err := StartSend(ctx, db, reg, sender)
		if errors.Is(err, ErrNotPending) {
			return ended()
		}
		if err != nil {
			return PullRequest{}, err
		}
		if err := d.send(ctx, reg, want); err != nil {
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

	// The client returns no error only for an answer with every value of want.
	return publish(want)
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

	// Without the record, the send would keep every later refusal from ending the
	// attempt. So it is made even if the caller has gone.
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

// pending returns the registration of k. If it is pending, want is what storage
// has to answer for it, and sent tells whether an earlier send can have
// registered it. Its errors are those of registration, and ErrMismatch.
func (k keyUse) pending(ctx context.Context, db *sql.DB) (reg Registration, want storageapiv1.Registration, sent bool, err error) {
	err = collabdb.Read(ctx, db, func(tx *sql.Tx) error {
		var err error
		reg, err = k.registration(ctx, tx)
		if err != nil || reg.State != statePending {
			return err
		}
		if want, err = reg.wanted(ctx, tx); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, selectSent, reg.RepositoryID, reg.PullRequestID, reg.Version.ID).Scan(&sent); err != nil {
			return fmt.Errorf("pulls: read the sends of a registration: %w", err)
		}
		return nil
	})
	return reg, want, sent, err
}

const selectSent = `
SELECT unresolved_sends > 0
FROM margit_collaboration.pull_request_registrations
WHERE repository_id = $1 AND pull_request_id = $2 AND version_id = $3`
