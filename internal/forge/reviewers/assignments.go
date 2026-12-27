package reviewers

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/KimNorgaard/margit/internal/forge/pulls"
	"github.com/KimNorgaard/margit/pkg/client"
)

// assignedReviewer is the body of the response to an assignment. It repeats the
// handle of the request, so a retry gets the same one after a rename.
type assignedReviewer struct {
	Handle string `json:"handle"`

	created bool // The status is 201, and otherwise 200.
}

func (h *handler) assignReviewer(r *http.Request, storage *client.Client) (any, error) {
	// The body comes first, as in readChange.
	handle, err := readHandle(r)
	if err != nil {
		return nil, err
	}
	key, err := readKey(r)
	if err != nil {
		return nil, err
	}
	caller, s, err := h.intentWriter(r, storage)
	if err != nil {
		return nil, err
	}

	a, err := s.assign(r.Context(), h.db, AssignRequest{
		RepositoryID: caller.RepositoryID, PullRequestID: r.PathValue("id"),
		AssignerAccountID: caller.AccountID, AssignerSubject: caller.Subject,
		Handle: handle, IdempotencyKey: key,
	})
	if err != nil {
		return nil, err
	}
	return assignedReviewer{handle, a.Created}, nil
}

// assign assigns the person with r's handle, for a caller whose access has been
// checked, and maps the errors. Nothing in the answer says why a person can't be
// assigned.
func (s search) assign(ctx context.Context, db *sql.DB, r AssignRequest) (Assignment, error) {
	a, done, err := StartAssignment(ctx, db, r)
	if err == nil && !done || errors.Is(err, ErrNotAssignable) {
		// Storage can fail to read account states and still check write access. So
		// it is asked about an account for every handle, or that failure would tell
		// a listed, suspended person from a handle that nobody has.
		accountID := cmp.Or(a.ReviewerAccountID, s.callerID)
		active, activeErr := s.active(ctx, []listing{{accountID: accountID}})
		switch {
		case activeErr != nil:
			return Assignment{}, activeErr
		case err == nil && slices.Contains(active, accountID):
			r.ReviewerAccountID = accountID
			a, err = Assign(ctx, db, r)
		default:
			// Another attempt with the key can have assigned the person since the
			// first lookup.
			a, done, err = StartAssignment(ctx, db, r)
			if err == nil && !done {
				err = ErrNotAssignable
			}
		}
	}
	if err := s.outcome(ctx, err); err != nil {
		return Assignment{}, err
	}
	return a, nil
}

// readHandle returns the handle in the body of an assignment. Assign checks its
// form, and "" stands for a missing one.
func readHandle(r *http.Request) (string, error) {
	b, err := readBody(r)
	if err != nil {
		return "", err
	}
	const message = "the body must be a JSON object with only the text field handle"
	var handle string
	in := struct {
		Handle *string `json:"handle"`
	}{&handle}
	if err := decodeObject(r, b, &in, message); err != nil {
		return "", err
	}
	if in.Handle == nil { // Only null clears the pointer.
		return "", &searchRefusal{http.StatusBadRequest, message}
	}
	return handle, nil
}

func (h *handler) removeReviewer(r *http.Request, storage *client.Client) (any, error) {
	if err := readNoFields(r); err != nil {
		return nil, err
	}
	key, err := readKey(r)
	if err != nil {
		return nil, err
	}
	caller, s, err := h.intentWriter(r, storage)
	if err != nil {
		return nil, err
	}
	err = Remove(r.Context(), h.db, RemoveRequest{
		RepositoryID: caller.RepositoryID, PullRequestID: r.PathValue("id"),
		RemoverAccountID: caller.AccountID, RemoverSubject: caller.Subject,
		Handle: r.PathValue("handle"), IdempotencyKey: key,
	})
	return nil, s.outcome(r.Context(), err)
}

// intentWriter is writer for a change to an assignment. It then checks the
// request's intent value, so a caller without write access doesn't learn whether
// a value is stale. Nothing may be looked up in the database before it returns.
func (h *handler) intentWriter(r *http.Request, storage *client.Client) (Request, search, error) {
	caller, err := h.writer(r, storage)
	if err != nil {
		return Request{}, search{}, err
	}
	if err := pulls.RequireIntent(r.Header, h.csrfKey, caller.AccountID, caller.RepositoryID); err != nil {
		if ref, ok := errors.AsType[interface {
			error
			HTTPStatus() int
		}](err); ok {
			err = &searchRefusal{ref.HTTPStatus(), ref.Error()}
		}
		return Request{}, search{}, err
	}
	return caller, search{tokenCheck(storage, h.credential, r.PathValue("org"), r.PathValue("repo")), caller.RepositoryID, caller.AccountID}, nil
}

// outcome maps what the database said about a change to an assignment, which is
// nil for a success. The caller can lose access in the meantime, and a refusal
// tells them about the pull request too, so it checks write access again. A
// change that was made stays, and a retry reports it once the caller has access.
func (s search) outcome(ctx context.Context, err error) error {
	err = assignmentError(err)
	if _, refused := errors.AsType[*searchRefusal](err); err != nil && !refused {
		return err
	}
	if _, activeErr := s.active(ctx, nil); activeErr != nil {
		return activeErr
	}
	return err
}

// assignmentError maps an error of StartAssignment, Assign or Remove whose
// idempotency key is well-formed. It returns nil for nil. The refusals for
// pulls.ErrMerging and pulls.ErrMerged wrap them, because the web UI explains each.
func assignmentError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrNotFound):
		return &searchRefusal{http.StatusNotFound, "pull request not found"}
	case errors.Is(err, ErrNotAssigned):
		return &searchRefusal{http.StatusNotFound, "nobody with this handle is assigned"}
	case errors.Is(err, ErrConflict):
		return &searchRefusal{http.StatusConflict, "the Idempotency-Key was used for another request"}
	case errors.Is(err, ErrClosed):
		return &searchRefusal{http.StatusConflict, "the pull request is closed"}
	case errors.Is(err, pulls.ErrMerging):
		return fmt.Errorf("%w: %w", pulls.ErrMerging, &searchRefusal{http.StatusConflict, "a merge of the pull request is pending"})
	case errors.Is(err, pulls.ErrMerged):
		return fmt.Errorf("%w: %w", pulls.ErrMerged, &searchRefusal{http.StatusConflict, "the pull request is already merged"})
	case errors.Is(err, ErrNotAssignable):
		return &searchRefusal{http.StatusUnprocessableEntity, "nobody with this handle can be assigned"}
	}
	return searchDatabaseError(err)
}
