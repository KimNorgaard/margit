package pulls

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

// ErrRegistrationUnconfirmed means that storage didn't return the registration that
// the forge recorded for the version, as after a restore. It would then refuse the
// merge and also its cancellation, so nothing was reserved.
var ErrRegistrationUnconfirmed = errors.New("pulls: storage doesn't confirm the registration of the version")

var errNotFastForward = &refusal{http.StatusUnprocessableEntity, "the version isn't a fast-forward of its target, so it can't be merged"}

// reserveMerge is everything that the merge route of the API does before it sends
// the merge to storage. fresh is that of MergeRequest.reserve.
//
// ErrUnregistered, ErrBindingTooLarge and ErrRegistrationUnconfirmed get their status
// from mergeRefusal.
func (h *handler) reserveMerge(r *http.Request, c call) (op MergeOperation, fresh bool, err error) {
	// The body comes first, as in openPull. It is the same as that of a close.
	in, err := readClose(r)
	if err != nil {
		return MergeOperation{}, false, err
	}
	req := MergeRequest{Version: in.Version, IdempotencyKey: in.IdempotencyKey}
	req.Actor, req.Version.RepositoryID, err = h.intentWriter(r.Context(), c, r.Header)
	if err != nil {
		return MergeOperation{}, false, err
	}
	req.Version.PullRequestID = r.PathValue("id")
	return c.merge(r.Context(), h.db, req, h.forgeCredential, func(ctx context.Context) error {
		return h.checkWrite(ctx, c, req.Version.RepositoryID)
	})
}

// merge is MergeRequest.reserve with the checks that don't depend on how the caller
// proved write access. The caller has checked write access for this request and then its
// intent value, or the form token in the web UI, and has set the version, the actor
// and the key of req. merge sets the rest. credential is the forge's own, and
// checkWrite returns errors that the caller may see.
//
// Unless the key already has a reservation, storage has to return the registration
// again first (docs/adr/0099-forge-writes-after-restore.md#merge). A restore stops
// these writes before it starts, so none can begin between that answer and the
// reservation.
func (c call) merge(ctx context.Context, db *sql.DB, req MergeRequest, credential string, checkWrite func(context.Context) error) (op MergeOperation, fresh bool, err error) {
	v := req.Version
	if !ulid.MatchString(v.PullRequestID) {
		return MergeOperation{}, false, databaseError(ErrNotFound)
	}
	req.Org, req.Repo = c.org, c.repo
	req.ForgeClientID, _, _ = strings.Cut(credential, ":")

	// The key comes last, as in StartRefresh. Otherwise a retry could miss the key of
	// an attempt that commits in between, and report its merge as another one.
	want, stateErr := v.wanted(ctx, db)
	op, err = ReplayMerge(ctx, db, req)
	if !errors.Is(err, ErrNotFound) {
		op, err = c.reserved(ctx, v.RepositoryID, op, err)
		return op, false, err
	}
	if stateErr != nil {
		_, err = c.reserved(ctx, v.RepositoryID, MergeOperation{}, stateErr)
		return MergeOperation{}, false, err
	}

	// Only recovery would end a reservation that storage is sure to refuse. This comes
	// after the replay, so it never hides a merge that the key already has.
	if req.browser && !fastForwards(want) {
		if err := c.checkRead(ctx, v.RepositoryID); err != nil {
			return MergeOperation{}, false, err
		}
		return MergeOperation{}, false, errNotFastForward
	}
	if err := c.confirmRegistration(ctx, credential, want); err != nil {
		if errors.Is(err, ErrRegistrationUnconfirmed) {
			// The route turns this error into an answer about the version.
			if accessErr := c.checkRead(ctx, v.RepositoryID); accessErr != nil {
				err = accessErr
			}
		}
		return MergeOperation{}, false, err
	}

	// The caller can have lost access while storage answered.
	if err := checkWrite(ctx); err != nil {
		return MergeOperation{}, false, err
	}
	op, fresh, err = req.reserve(ctx, db)
	op, err = c.reserved(ctx, v.RepositoryID, op, err)
	return op, fresh && err == nil, err
}

// reserved is created for a merge. The reservation stays after a refusal, and
// recovery ends it.
func (c call) reserved(ctx context.Context, repositoryID string, op MergeOperation, err error) (MergeOperation, error) {
	if err == nil || tellsState(err) || errors.Is(err, ErrUnregistered) || errors.Is(err, ErrBindingTooLarge) {
		if err := c.checkRead(ctx, repositoryID); err != nil {
			return MergeOperation{}, err
		}
	}
	if err != nil {
		return MergeOperation{}, databaseError(err)
	}
	return op, nil
}

// fastForwards reports whether a merge of the registered version moves its target
// forward, by the rule that storage applies.
func fastForwards(v storageapiv1.Registration) bool {
	return v.MergeBase == v.TargetOid && v.SourceOid != v.TargetOid
}

// confirmRegistration returns nil only if storage answers now with every value of
// want, for the marker in it.
func (c call) confirmRegistration(ctx context.Context, credential string, want storageapiv1.Registration) error {
	err := c.client.GetRegistration(ctx, c.org, c.repo, credential, want)
	if err == nil {
		return nil
	}
	var code string
	if e, ok := errors.AsType[*client.Error](err); ok {
		code = e.Code
	}
	switch {
	case code == client.CodeInvalidForgeClient:
		return errors.New("pulls: storage refused the forge credential")
	case code == client.CodeNotRegistered, status(err) == http.StatusConflict, errors.Is(err, client.ErrRegistrationMismatch):
		return ErrRegistrationUnconfirmed
	}
	return storageError("registration", err)
}

// wanted returns what storage has to answer for the registration of v. Its errors
// are those of registered.
func (v VersionRef) wanted(ctx context.Context, db *sql.DB) (want storageapiv1.Registration, err error) {
	err = collabdb.ReadRepository(ctx, db, v.RepositoryID, func(tx *sql.Tx) error {
		_, reg, err := v.registered(ctx, tx)
		if err != nil {
			return err
		}
		want, err = reg.wanted(ctx, tx)
		return err
	})
	return want, err
}
