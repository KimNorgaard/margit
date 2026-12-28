package pulls

import (
	"context"
	"crypto/hmac"
	"crypto/sha512"
	"database/sql"
	"encoding/base64"
	"errors"
	"net/http"
	"strings"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

// MergeContinuation is a visitor's request to confirm a merge that they reserved with
// PostMerge. All its strings but VersionID come from the path of the request. It holds a
// secret, so never log it.
type MergeContinuation struct {
	Org, Repo, PullRequestID string

	// VersionID is the version on the page that gets the link. MergeTicket ignores it,
	// because its continuation names one merge.
	VersionID string

	// Continuation is the value in the link on the page of the pull request.
	Continuation string

	// CSRFKey is the key of WriteIntent.
	CSRFKey [32]byte

	// WriteAccess is that of CommentPost.
	WriteAccess func(ctx context.Context) (repositoryID string, err error)
}

// MergeTicket asks storage for the ticket of the pending merge that p names. The ticket
// goes only into the redirect to storage's page, and never into a page, a log or the
// database. It changes nothing in the forge, and another call gets another ticket for the
// same merge.
//
// storage has a read token of the visitor's session, and credential is the forge's own,
// as for client.IssueMergeTicket. The caller has checked where the request came from.
//
// An error that has a method HTTPStatus is a refusal. 404 is the same for a pull request
// that doesn't exist, one without a merge that the visitor can confirm and a wrong
// continuation. 409 means that storage refused the ticket. No error holds the ticket, the
// operation ID, or text from storage or the database.
func MergeTicket(ctx context.Context, db *sql.DB, storage *client.Client, credential string, p MergeContinuation) (string, error) {
	op, err := p.pending(ctx, db, storage)
	if err != nil {
		return "", err
	}
	if !hmac.Equal([]byte(p.Continuation), []byte(op.continuation(p.CSRFKey))) {
		return "", errNoContinuation
	}
	ticket, err := storage.IssueMergeTicket(ctx, op.Org, op.Repo, credential, storageapiv1.MergeTicketRequest{Binding: op.Binding, Deadline: op.Deadline})
	if err != nil {
		return "", ticketError(err)
	}
	return ticket, nil
}

// MergeLink returns the continuation for the link that leads to MergeTicket. It makes the
// same checks, ignores p.Continuation, and asks storage for no ticket. Its errors follow the
// same rules, and status 404 is also the answer for a merge of another version than
// p.VersionID, which the visitor hasn't seen.
//
// Access can end during the lookup. After any result, the caller must check that the
// visitor can still read the repository before it sends anything about the pull request.
func MergeLink(ctx context.Context, db *sql.DB, storage *client.Client, p MergeContinuation) (string, error) {
	op, err := p.pending(ctx, db, storage)
	if err != nil {
		return "", err
	}
	if op.Binding.VersionId != p.VersionID {
		return "", errNoContinuation
	}
	return op.continuation(p.CSRFKey), nil
}

// pending returns the merge that the visitor can confirm, after it checked their access. It
// doesn't look at p.Continuation.
func (p MergeContinuation) pending(ctx context.Context, db *sql.DB, storage *client.Client) (MergeOperation, error) {
	c := call{client: storage, org: p.Org, repo: p.Repo}
	noForm := func(string, string) error { return nil }
	actor, repositoryID, err := c.sessionWriter(ctx, noForm, p.WriteAccess)
	if err != nil {
		return MergeOperation{}, err
	}
	if !ulid.MatchString(p.PullRequestID) {
		return MergeOperation{}, errNoContinuation
	}
	op, err := PendingBrowserMerge(ctx, db, repositoryID, p.PullRequestID, actor)
	if errors.Is(err, ErrNotFound) {
		return MergeOperation{}, errNoContinuation
	}
	if err != nil {
		return MergeOperation{}, databaseError(err)
	}
	return op, nil
}

var errNoContinuation = &refusal{http.StatusNotFound, "no pending merge that the visitor can confirm with this link"}

// continuation returns the value that names op in a link, because no page may show the
// operation ID. It proves nothing about the visitor
// (docs/adr/0113-browser-merge-handoff.md#the-continuation).
func (op MergeOperation) continuation(csrfKey [32]byte) string {
	b := op.Binding
	m := hmac.New(sha512.New384, csrfKey[:])
	m.Write([]byte(strings.Join([]string{"margit-browser-merge-v1", b.ActorAccountId, b.RepositoryId, b.OperationId}, "\x00")))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// ticketError is storageError for client.IssueMergeTicket. Storage authenticates only the
// forge there, so a 401 or 403 is an outage and says nothing about the visitor. A 422 can
// be a deadline that passed on the way.
func ticketError(err error) error {
	if e, ok := errors.AsType[*client.Error](err); ok {
		switch {
		case e.Code == client.CodeMergeRefused, e.StatusCode == http.StatusUnprocessableEntity:
			return &refusal{http.StatusConflict, "storage refused a ticket for the merge"}
		case e.StatusCode == http.StatusUnauthorized, e.StatusCode == http.StatusForbidden:
			return errors.New("pulls: storage refused the forge credential on the merge ticket request")
		}
	}
	return storageError("merge ticket", err)
}
