package pulls

import (
	"context"
	"database/sql"
	"net/http"
	"strings"

	"github.com/KimNorgaard/margit/pkg/client"
)

// PageRequest names what ReadList or ReadPull reads. All of it comes from the
// visitor's request.
type PageRequest struct {
	Org, Repo string

	// ID is that of the pull request. ReadList ignores it.
	ID string

	// Cursor is what the same function returned for the previous page, and "" for
	// the first one.
	Cursor string
}

// ReadList returns a page of the repository's pull requests for the web UI,
// with the checks and the default limit of the API's list. storage acts as the
// signed-in visitor. next is the cursor of the next page, and "" on the last
// one.
//
// An error that has a method HTTPStatus is a refusal with the status of the
// API. No error holds text from storage or the database.
func ReadList(ctx context.Context, db *sql.DB, storage *client.Client, r PageRequest) (prs []PullRequest, next string, err error) {
	if err := checkCursor(r.Cursor); err != nil {
		return nil, "", err
	}
	c := call{client: storage, org: r.Org, repo: r.Repo}
	prs, more, err := c.list(ctx, db, r.Cursor, defaultLimit)
	if err != nil {
		return nil, "", err
	}
	if more {
		next = prs[len(prs)-1].ID
	}
	return prs, next, nil
}

// PullView is a pull request with a page of the comments on its current
// version.
type PullView struct {
	PullRequest PullRequest

	// Outdated means that a branch has left the recorded commits.
	Outdated bool

	Comments []Comment

	// Next is the cursor of the next page of comments, and "" on the last one. It
	// is opaque, and only ReadPull accepts it.
	Next string
}

// ReadPull returns one pull request for the web UI, with the checks and the
// default limit of the API's routes for a pull request and its comments. The
// cursor pages the comments, and errors are as for ReadList.
//
// A malformed cursor is a refusal with status 422. If the pull request has
// another current version than the previous page showed, or gets one during the
// read, the refusal is a 409, and the caller starts again without a cursor.
func ReadPull(ctx context.Context, db *sql.DB, storage *client.Client, r PageRequest) (PullView, error) {
	version, after, err := splitCommentCursor(r.Cursor)
	if err != nil {
		return PullView{}, err
	}
	c := call{client: storage, org: r.Org, repo: r.Repo}
	pr, outdated, err := c.current(ctx, db, r.ID)
	if err != nil {
		return PullView{}, err
	}
	stale := r.Cursor != "" && version != pr.Version.ID
	var comments []Comment
	var more bool
	if !stale {
		shown := pr.Version.ID
		comments, more, err = ListComments(ctx, db, VersionRef{pr.RepositoryID, pr.ID, shown}, after, defaultLimit)
		if err != nil {
			return PullView{}, databaseError(err)
		}

		// A refresh can commit while storage answers. The comments belong to the
		// current version only if it is still the same after they were read.
		pr, err = Get(ctx, db, pr.RepositoryID, pr.ID)
		if err != nil {
			return PullView{}, databaseError(err)
		}
		stale = pr.Version.ID != shown
	}

	// A conflict tells the caller about the pull request, as a success does.
	if err := c.checkRead(ctx, pr.RepositoryID); err != nil {
		return PullView{}, err
	}
	if stale {
		return PullView{}, &refusal{http.StatusConflict, "the pull request has another current version now"}
	}
	v := PullView{PullRequest: pr, Outdated: outdated, Comments: comments}
	if more {
		v.Next = pr.Version.ID + "." + comments[len(comments)-1].ID
	}
	return v, nil
}

// splitCommentCursor returns the version and the last comment of the previous
// page from <version ID>.<comment ID>, or two empty strings for the first page.
func splitCommentCursor(cursor string) (version, comment string, err error) {
	if cursor == "" {
		return "", "", nil
	}
	version, comment, _ = strings.Cut(cursor, ".")
	if !ulid.MatchString(version) || !ulid.MatchString(comment) {
		return "", "", &refusal{http.StatusUnprocessableEntity, "invalid cursor"}
	}
	return version, comment, nil
}

// list is List for the repository of c, with every access check.
func (c call) list(ctx context.Context, db *sql.DB, before string, limit int) ([]PullRequest, bool, error) {
	_, repo, err := c.access(ctx)
	if err != nil {
		return nil, false, err
	}
	prs, more, err := List(ctx, db, repo.Id, before, limit)
	if err != nil {
		return nil, false, databaseError(err)
	}
	if err := c.checkRead(ctx, repo.Id); err != nil {
		return nil, false, err
	}
	return prs, more, nil
}

// current returns a pull request with its current version, and whether that is
// outdated. The caller must call checkRead before it sends any of it, because
// neither a list of branches nor a comparison says which repository it read,
// and compareOutdated takes a repository that is gone for a deleted branch.
func (c call) current(ctx context.Context, db *sql.DB, id string) (pr PullRequest, outdated bool, err error) {
	_, repo, err := c.access(ctx)
	if err != nil {
		return PullRequest{}, false, err
	}
	if !ulid.MatchString(id) {
		return PullRequest{}, false, databaseError(ErrNotFound)
	}
	pr, err = Get(ctx, db, repo.Id, id)
	if err != nil {
		return PullRequest{}, false, databaseError(err)
	}
	outdated, err = c.outdated(ctx, pr.Version)
	if err != nil {
		return PullRequest{}, false, err
	}
	return pr, outdated, nil
}
