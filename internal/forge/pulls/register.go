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

// register answers a POST whose idempotency key has started a registration. run
// calls the Dispatcher's Open or Refresh, which finishes the registration or tells
// what became of it. The caller of register has made the checks of Open for this
// request.
//
// No answer opens or refreshes without registration, because storage can have it.
func (h *handler) register(ctx context.Context, c call, repositoryID string, run func(Dispatcher) (PullRequest, error)) (int, any, error) {
	var accessErr error
	pr, err := run(Dispatcher{
		Storage: c.client, Credential: h.forgeCredential, Org: c.org, Repo: c.repo,
		CheckWrite: func(ctx context.Context) error {
			accessErr = h.checkWrite(ctx, c, repositoryID)
			return accessErr
		},
	})
	message := ""
	switch {
	case accessErr != nil:
		return 0, nil, accessErr
	case errors.Is(err, ErrUnpublished):
		return 0, nil, pendingError(err)
	case errors.Is(err, ErrNotPending):
		message = "storage refused to register the version, so a new request needs a new Idempotency-Key"
	case errors.Is(err, ErrOtherLogin):
		message = "another login of this account started the request, and only that login can finish it"
	default:
		return c.refreshed(ctx, repositoryID, pr, err)
	}

	// Both tell the caller about the repository, as a success does.
	if err := c.checkRead(ctx, repositoryID); err != nil {
		return 0, nil, err
	}
	return 0, nil, &refusal{http.StatusConflict, message}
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
// registration. Storage refuses to register a version of any other one.
func openedRegistered(ctx context.Context, db *sql.DB, repositoryID, id string) (bool, error) {
	var ok bool
	err := collabdb.Read(ctx, db, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (`+selectOpening+`)`, repositoryID, id).Scan(&ok); err != nil {
			return fmt.Errorf("pulls: read the registration of a pull request: %w", err)
		}
		return nil
	})
	return ok, err
}
