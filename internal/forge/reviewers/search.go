package reviewers

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"

	"github.com/KimNorgaard/margit/internal/forge/collabdb"
	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

const (
	// searchBatch is how many listings are read and checked at once. It is the
	// most account IDs that client.ActiveAccounts takes.
	searchBatch = 100

	maxSearchLimit = 100
)

var (
	searchText = regexp.MustCompile(`^[a-z0-9_-]{0,64}$`)
	searchULID = regexp.MustCompile(`^[0-7][0-9A-HJKMNP-TV-Z]{25}$`)

	errTwoRepositories = errors.New("reviewers: the repository's name led to two repositories")

	errNoRepository = &searchRefusal{http.StatusNotFound, "repository not found"}

	// errUnreadable is the refusal of a caller who can't read the repository. The
	// web UI answers it like a missing repository.
	errUnreadable = &searchRefusal{http.StatusForbidden, "forbidden"}
)

// SearchRequest names the reviewers to find. All of it comes from the caller's
// request.
type SearchRequest struct {
	Org, Repo string

	// Prefix starts the handle of every match, literally. An empty one matches
	// every listing.
	Prefix string

	// Cursor is what Search returned for the previous page, and "" for the first
	// one.
	Cursor string

	Limit int // 1 to 100
}

// Search returns the handles, in byte order, of people who are listed as
// reviewers in the repository and whose accounts are active. next is the cursor
// of the next page, and "" on the last one. Neither shows that someone was left
// out.
//
// storage acts as the caller, who must be a person with an account and write
// access. credential is the forge's secret for client.ActiveAccounts. A match
// need not be able to read the repository.
//
// An error that has a method HTTPStatus is a refusal, and its text may be shown
// to the caller. Any other error means that storage or the database can't
// answer. No error holds text from either, or the search. There is never a
// partial result.
func Search(ctx context.Context, db *sql.DB, storage *client.Client, credential string, r SearchRequest) (handles []string, next string, err error) {
	if err := r.check(); err != nil {
		return nil, "", err
	}

	s, err := begin(ctx, storage, tokenCheck(storage, credential, r.Org, r.Repo), r.Org, r.Repo)
	if err != nil {
		return nil, "", err
	}
	return s.find(ctx, db, r)
}

// find is Search for a valid r and a caller whose access begin has checked.
func (s search) find(ctx context.Context, db *sql.DB, r SearchRequest) (handles []string, next string, err error) {
	after := r.Cursor
	for {
		batch, err := listed(ctx, db, s.repositoryID, r.Prefix, after)
		if err != nil {
			return nil, "", searchDatabaseError(err)
		}

		// Storage can fail to read account states and still check write access. So
		// it is asked about the caller if nobody is left, or that failure would tell
		// a listed, suspended person from a handle that nobody has. This also checks
		// write access after the last lookup.
		ask := batch
		if len(ask) == 0 {
			ask = []listing{{accountID: s.callerID}}
		}
		active, err := s.active(ctx, ask)
		if err != nil {
			return nil, "", err
		}
		for _, l := range batch {
			if !slices.Contains(active, l.accountID) {
				continue
			}
			if len(handles) == r.Limit {
				return handles, handles[r.Limit-1], nil
			}
			handles = append(handles, l.handle)
		}
		if len(batch) < searchBatch {
			return handles, "", nil
		}
		after = batch[len(batch)-1].handle
	}
}

func (r SearchRequest) check() error {
	if !searchText.MatchString(r.Prefix) {
		return &searchRefusal{http.StatusUnprocessableEntity, "q must be at most 64 characters from a-z, 0-9, _ and -"}
	}
	return checkPage(r.Cursor, r.Limit)
}

// checkPage checks the cursor, which is a handle or "", and the limit of a page.
func checkPage(cursor string, limit int) error {
	switch {
	case !searchText.MatchString(cursor):
		return &searchRefusal{http.StatusUnprocessableEntity, "invalid cursor"}
	case limit < 1 || limit > maxSearchLimit:
		return &searchRefusal{http.StatusUnprocessableEntity, fmt.Sprintf("limit must be an integer from 1 to %d", maxSearchLimit)}
	}
	return nil
}

type listing struct{ accountID, handle string }

// listed returns up to searchBatch unexpired listings with handles after the
// given one.
func listed(ctx context.Context, db *sql.DB, repositoryID, prefix, after string) (found []listing, err error) {
	err = collabdb.ReadRepository(ctx, db, repositoryID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, selectListed, repositoryID, prefix, after, searchBatch)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var l listing
			if err := rows.Scan(&l.accountID, &l.handle); err != nil {
				return err
			}
			found = append(found, l)
		}
		return rows.Err()
	})
	return found, err
}

// selectListed compares handles byte by byte, because their column has the C
// collation. The transaction can wait for a migration after it starts, so
// expiry is compared with the time of the statement and not with now().
const selectListed = `
SELECT p.account_id, p.handle
FROM margit_collaboration.reviewer_listings l
JOIN margit_collaboration.profiles p ON p.account_id = l.account_id
WHERE l.repository_id = $1 AND l.expires_at > statement_timestamp()
	AND starts_with(p.handle, $2) AND p.handle > $3
ORDER BY p.handle
LIMIT $4`

// access returns the caller and the ID of the repository, which storage lets
// them read. It refuses anyone but a person with an account, so AccountId is set.
func access(ctx context.Context, storage *client.Client, org, repo string) (*storageapiv1.Caller, string, error) {
	caller, err := storage.VerifiedCaller(ctx)
	if err != nil {
		return nil, "", searchStorageError("caller", err)
	}
	if caller.Kind != "human" || caller.AccountId == nil {
		return nil, "", &searchRefusal{http.StatusForbidden, "only a person with an account can do this"}
	}
	got, err := storage.GetRepo(ctx, org, repo)
	e, ok := errors.AsType[*client.Error](err)
	switch {
	case errors.Is(err, client.ErrName) || ok && e.StatusCode == http.StatusNotFound:
		return nil, "", errNoRepository
	case ok && e.StatusCode == http.StatusForbidden:
		return nil, "", errUnreadable
	case err != nil:
		return nil, "", searchStorageError("repository", err)
	}
	if !searchULID.MatchString(got.Id) {
		return nil, "", errors.New("reviewers: storage sent a missing or malformed repository ID")
	}
	return caller, got.Id, nil
}

// activeCheck asks storage which accounts are active, for a caller who can write
// to the repository whose ID it returns. Its errors are those of Search.
type activeCheck func(ctx context.Context, accountIDs []string) (repositoryID string, active []string, err error)

// tokenCheck is the activeCheck of a caller with an access token.
func tokenCheck(storage *client.Client, credential, org, repo string) activeCheck {
	return func(ctx context.Context, accountIDs []string) (string, []string, error) {
		got, err := storage.ActiveAccounts(ctx, org, repo, credential, accountIDs)
		if err != nil {
			return "", nil, searchStorageError("active accounts", err)
		}
		return got.RepositoryId, got.AccountIds, nil
	}
}

// search is what every active accounts request of one operation shares.
type search struct {
	check        activeCheck
	repositoryID string
	callerID     string // the caller's account
}

// begin checks the caller, the repository and write access, which has to happen
// before anything is looked up in the database.
func begin(ctx context.Context, storage *client.Client, check activeCheck, org, repo string) (search, error) {
	caller, repositoryID, err := access(ctx, storage, org, repo)
	if err != nil {
		return search{}, err
	}
	s := search{check, repositoryID, *caller.AccountId}

	// Without IDs this checks only write access and the repository ID.
	_, err = s.active(ctx, nil)
	return s, err
}

// active returns the IDs of the accounts in batch that are active. It fails
// unless the caller can write to the repository and its name still leads to the
// same ID.
func (s search) active(ctx context.Context, batch []listing) ([]string, error) {
	ids := make([]string, len(batch))
	for i, l := range batch {
		ids[i] = l.accountID
	}
	repositoryID, active, err := s.check(ctx, ids)
	if err != nil {
		return nil, err
	}
	if repositoryID != s.repositoryID {
		return nil, errTwoRepositories
	}
	return active, nil
}

// searchRefusal is an error whose message the caller may see.
type searchRefusal struct {
	status  int
	message string
}

func (r *searchRefusal) Error() string { return r.message }

// HTTPStatus is the status of the refusal in the Forge API.
func (r *searchRefusal) HTTPStatus() int { return r.status }

// searchStorageError passes on what storage decided about the caller. Any other
// error keeps only the step and the status, because err can hold text from a
// response.
func searchStorageError(step string, err error) error {
	e, ok := errors.AsType[*client.Error](err)
	switch {
	case !ok && errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("reviewers: storage took too long on the %s request", step)
	case !ok:
		return fmt.Errorf("reviewers: no valid answer from storage on the %s request", step)
	case e.Code == client.CodeInvalidReviewerClient:
		return errors.New("reviewers: storage refused the reviewer secret")
	case e.StatusCode == http.StatusUnauthorized:
		return &searchRefusal{e.StatusCode, "storage refused the access token"}
	case e.StatusCode == http.StatusForbidden:
		return &searchRefusal{e.StatusCode, "forbidden"}
	case e.StatusCode == http.StatusTooManyRequests:
		return &searchRefusal{e.StatusCode, "storage is busy, try again later"}
	}
	return fmt.Errorf("reviewers: storage answered the %s request with status %d", step, e.StatusCode)
}

// searchDatabaseError drops the text of err, which can name the database's host
// and user, or quote a record.
func searchDatabaseError(err error) error {
	for _, state := range []error{collabdb.ErrMissing, collabdb.ErrOutdated, collabdb.ErrIncompatible, collabdb.ErrUnavailable} {
		if errors.Is(err, state) {
			return state
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return errors.New("reviewers: the database took too long")
	}
	return errors.New("reviewers: the database failed")
}
