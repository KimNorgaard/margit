package pulls

import (
	"context"
	"database/sql"
	"net/http"
	"strings"
	"time"

	"github.com/KimNorgaard/margit/pkg/client"
)

const (
	// pageCompareTimeout bounds the comparison of the branches for the page of a pull
	// request.
	pageCompareTimeout = 10 * time.Second

	// pageReserve is the part of a page's time that this comparison leaves for the
	// rest: the diff of ReadReview, and the access checks before and after that. The web
	// UI gives the whole page 40 seconds.
	pageReserve = reviewTimeout + 2*reviewReserve
)

// PageRequest names what ReadList, ReadPull, ReadVersion or ReadVersions reads. All
// of it comes from the visitor's request.
type PageRequest struct {
	Org, Repo string

	// ID is that of the pull request. ReadList ignores it.
	ID string

	// Version is that of one of its versions, which need not be the current one.
	// Only ReadVersion uses it.
	Version string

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

// PullView is a pull request with one version, which is the current one unless
// ReadVersion returned it, and a page of the comments on that version.
type PullView struct {
	PullRequest PullRequest

	// Outdated means that a branch has left the recorded commits. ReadVersion
	// doesn't look at the branches and leaves it false.
	Outdated bool

	// Movement says which branch has moved and whether the target can fast-forward
	// to the source. ReadPull always sets it for an open pull request. It can be nil
	// for another one, because nobody can refresh that. CompareErr says why a
	// comparison failed that Outdated didn't need.
	Movement   *Movement
	CompareErr error

	// MatchErr says why storage's record of branch moves is unknown. Movement then has
	// only what the tips show.
	MatchErr error

	// Refreshable means that PostRefresh would accept the branches as Movement has
	// them.
	Refreshable bool

	// Superseded means that the pull request has another current version.
	Superseded bool

	Comments []Comment

	// Next is the cursor of the next page of comments, and "" on the last one. It
	// is opaque, and only the function that returned it accepts it.
	Next string
}

// ReadPull returns one pull request for the web UI, with the checks and the
// default limit of the API's routes for a pull request and its comments. The
// cursor pages the comments, and errors are as for ReadList.
//
// A malformed cursor is a refusal with status 422. If the pull request has
// another current version than the previous page showed, or gets one during the
// read, the refusal is a 409, and the caller starts again without a cursor.
//
// moved adds storage's record of branch moves to Movement, unless it is nil
// (docs/adr/0132-matched-branch-movement.md).
func ReadPull(ctx context.Context, db *sql.DB, storage *client.Client, moved MovedFunc, r PageRequest) (PullView, error) {
	version, after, err := splitCursor(r.Cursor)
	if err != nil {
		return PullView{}, err
	}
	c := call{client: storage, org: r.Org, repo: r.Repo, moved: moved}
	pr, err := c.current(ctx, db, r.ID)
	if err != nil {
		return PullView{}, err
	}
	var v PullView
	var comments []Comment
	var more bool
	shown := pr.Version.ID
	stale := r.Cursor != "" && version != shown
	for {
		if pr.State == stateOpen {
			var m Movement
			m, v.CompareErr, err = c.movement(ctx, pr.Version, pageCompareTimeout, pageReserve, c.matching(db, pr, &v.MatchErr))
			v.Outdated, v.Movement, v.Refreshable = m.Outdated, &m, m.checkRefresh() == nil
		} else {
			v.Outdated, err = c.outdated(ctx, pr.Version)
		}
		if err != nil {
			return PullView{}, err
		}
		if stale {
			break
		}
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

		// A canceled merge opens the pull request again, and its page then needs the
		// movement. The second pass sets it, so there is no third.
		if stale || pr.State != stateOpen || v.Movement != nil {
			break
		}
	}

	// A conflict tells the caller about the pull request, as a success does.
	if err := c.checkRead(ctx, pr.RepositoryID); err != nil {
		return PullView{}, err
	}
	if stale {
		return PullView{}, &refusal{http.StatusConflict, "the pull request has another current version now"}
	}
	v.PullRequest, v.Comments = pr, comments
	if more {
		v.Next = pr.Version.ID + "." + comments[len(comments)-1].ID
	}
	return v, nil
}

// ReadVersion returns a pull request with the version r.Version in place of the
// current one for the web UI, with the checks and the default limit of the API's
// route for the comments on a version. Errors are as for ReadPull, except that a
// refresh is none, because the comments stay with their version.
func ReadVersion(ctx context.Context, db *sql.DB, storage *client.Client, r PageRequest) (PullView, error) {
	if err := checkCursor(r.Cursor); err != nil {
		return PullView{}, err
	}
	c := call{client: storage, org: r.Org, repo: r.Repo}
	pr, err := c.version(ctx, db, r.ID, r.Version)
	if err != nil {
		return PullView{}, err
	}
	comments, more, err := ListComments(ctx, db, VersionRef{pr.RepositoryID, pr.ID, pr.Version.ID}, r.Cursor, defaultLimit)
	if err != nil {
		return PullView{}, databaseError(err)
	}

	// GetVersion doesn't say which version is current.
	current, err := Get(ctx, db, pr.RepositoryID, pr.ID)
	if err != nil {
		return PullView{}, databaseError(err)
	}
	if err := c.checkRead(ctx, pr.RepositoryID); err != nil {
		return PullView{}, err
	}
	pr.State = current.State
	v := PullView{PullRequest: pr, Superseded: current.Version.ID != pr.Version.ID, Comments: comments}
	if more {
		v.Next = comments[len(comments)-1].ID
	}
	return v, nil
}

// VersionPage is a page of the versions of a pull request.
type VersionPage struct {
	Versions []Version // as from ListVersions

	// CurrentID is the ID of the current version, which can be on another page.
	CurrentID string

	// Next is the cursor of the next page, and "" on the last one. It is opaque,
	// and only ReadVersions accepts it.
	Next string
}

// ReadVersions returns a page of the versions of a pull request for the web UI,
// with the checks and the default limit of the API's list. Errors are as for
// ReadPull. The refusal with status 409 means that the pull request was refreshed
// since the previous page, because the new version can be missing from both.
func ReadVersions(ctx context.Context, db *sql.DB, storage *client.Client, r PageRequest) (VersionPage, error) {
	shown, before, err := splitCursor(r.Cursor)
	if err != nil {
		return VersionPage{}, err
	}
	c := call{client: storage, org: r.Org, repo: r.Repo}
	_, repo, err := c.access(ctx)
	if err != nil {
		return VersionPage{}, err
	}
	if !ulid.MatchString(r.ID) {
		return VersionPage{}, databaseError(ErrNotFound)
	}
	versions, current, more, err := ListVersions(ctx, db, repo.Id, r.ID, before, defaultLimit)
	if err != nil {
		return VersionPage{}, databaseError(err)
	}
	if err := c.checkRead(ctx, repo.Id); err != nil {
		return VersionPage{}, err
	}
	if r.Cursor != "" && shown != current {
		return VersionPage{}, &refusal{http.StatusConflict, "the pull request has another current version now"}
	}
	p := VersionPage{Versions: versions, CurrentID: current}
	if more {
		p.Next = current + "." + versions[len(versions)-1].ID
	}
	return p, nil
}

// splitCursor returns the current version and the last comment or version of the
// previous page from <version ID>.<last ID>, or two empty strings for the first
// page.
func splitCursor(cursor string) (version, last string, err error) {
	if cursor == "" {
		return "", "", nil
	}
	version, last, _ = strings.Cut(cursor, ".")
	if !ulid.MatchString(version) || !ulid.MatchString(last) {
		return "", "", &refusal{http.StatusUnprocessableEntity, "invalid cursor"}
	}
	return version, last, nil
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

// current returns a pull request with its current version, after the first access
// check. The caller must call checkRead before it sends any of it, after movement
// or outdated, because neither a list of branches nor a comparison says which
// repository it read, and both take a repository that is gone for a deleted branch.
func (c call) current(ctx context.Context, db *sql.DB, id string) (PullRequest, error) {
	_, repo, err := c.access(ctx)
	if err != nil {
		return PullRequest{}, err
	}
	if !ulid.MatchString(id) {
		return PullRequest{}, databaseError(ErrNotFound)
	}
	pr, err := Get(ctx, db, repo.Id, id)
	return pr, databaseError(err)
}
