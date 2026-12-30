package pulls

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
	"github.com/KimNorgaard/margit/pkg/client"
)

// ErrUnregistrable means that storage can't register the version, because review is
// off or has ended in the repository or the pull request was opened without
// registration, or that the forge has no credential to register with. Only a
// request with a browser session gets it, and the API still works there.
var ErrUnregistrable = errors.New("pulls: storage can't register the version")

// ErrUnchanged means that both branches still point at the commits of the version to
// refresh, and that no move away and back is known. Only a request with a browser session
// gets it, and the API adds a version with the same commits.
var ErrUnchanged = errors.New("pulls: the branches haven't moved")

// ErrRebaseNeeded means that the branches have diverged and the source still points at
// the commit of the version to refresh. A new version couldn't be merged either. Only a
// request with a browser session gets it, and the API adds the version.
var ErrRebaseNeeded = errors.New("pulls: the source branch needs a rebase")

// ErrIntegrated means that the target contains the source, so a new version would have
// no changes. It doesn't mean that the pull request was merged. Only a request with a
// browser session gets it, and the API adds the version.
var ErrIntegrated = errors.New("pulls: the target branch contains the source branch")

// checkMarker returns an error if marker, from a comparison, is empty and d acts for
// a browser session, which never opens or refreshes without registration
// (docs/adr/0090-browser-review-actions.md#rollout).
func (d Dispatcher) checkMarker(marker string) error {
	if marker != "" || d.Sessions == nil {
		return nil
	}
	return fmt.Errorf("%w: %w", ErrUnregistrable, &refusal{http.StatusUnprocessableEntity, "storage can't register this pull request"})
}

// checkMoved returns an error if d acts for a browser session and the web UI may not
// refresh v with the comparison in now. The page made the same check, but a branch can
// have moved since.
func (d Dispatcher) checkMoved(v Version, now OpenRequest) error {
	if d.Sessions == nil {
		return nil
	}
	m, err := comparedMovement(v, now.SourceOID, now.TargetOID, now.MergeBaseOID)
	if err != nil {
		return err
	}
	return m.checkRefresh()
}

// register answers a request whose idempotency key has started a registration. run
// calls the Open or Refresh of the Dispatcher it gets, which finishes the
// registration or tells what became of it. The caller of register has made the
// checks of Open for this request.
//
// A refusal wraps ErrNotPending if only a new key can start another attempt, and
// ErrOtherLogin if the first login can still finish this one.
//
// No answer opens or refreshes without registration, because storage can have it.
func (c call) register(ctx context.Context, repositoryID string, d Dispatcher, run func(Dispatcher) (PullRequest, error)) (PullRequest, error) {
	var accessErr error
	checkWrite := d.CheckWrite
	d.CheckWrite = func(ctx context.Context) error {
		accessErr = checkWrite(ctx)
		return accessErr
	}
	pr, err := run(d)
	var (
		reason  error
		message string
	)
	switch {
	case accessErr != nil:
		return PullRequest{}, accessErr
	case errors.Is(err, ErrUnpublished):
		return PullRequest{}, pendingError(err)
	case errors.Is(err, ErrNotPending):
		reason, message = ErrNotPending, "storage refused to register the version, so a new request needs a new Idempotency-Key"
	case errors.Is(err, ErrOtherLogin):
		reason, message = ErrOtherLogin, "another login of this account started the request, and only that login can finish it"
	default:
		return c.refreshed(ctx, repositoryID, pr, err)
	}

	// Both tell the caller about the repository, as a success does.
	if err := c.checkRead(ctx, repositoryID); err != nil {
		return PullRequest{}, err
	}
	return PullRequest{}, fmt.Errorf("%w: %w", reason, &refusal{http.StatusConflict, message})
}

// pendingError describes err, which wraps ErrUnpublished, for the log. It isn't a
// refusal even for a 401 or a 403, because storage can have committed the
// registration, and a 403 can be about the forge's own credential.
func pendingError(err error) error {
	if e, ok := errors.AsType[*client.Error](err); ok {
		return fmt.Errorf("pulls: a registration is pending after status %d and code %q from storage", e.StatusCode, e.Code)
	}
	return errors.New("pulls: a registration is pending, because nothing was sent to storage or no valid answer came")
}

// openedRegistered reports whether the pull request was opened with a
// registration. Storage refuses to register a version of any other one. If several
// registrations claim to have opened it, the error is errInconsistent, because false
// would let a refresh go on without registration.
func openedRegistered(ctx context.Context, db *sql.DB, repositoryID, id string) (bool, error) {
	var ok bool
	err := collabdb.Read(ctx, db, func(tx *sql.Tx) error {
		_, _, err := readOpening(ctx, tx, repositoryID, id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		ok = err == nil
		return err
	})
	return ok, err
}
