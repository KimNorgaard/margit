package pulls

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
	"github.com/KimNorgaard/margit/pkg/client"
)

const (
	// reviewTimeout bounds the comparison and the patch of ReadReview together. The
	// page has other content, which a slow diff must not hold up.
	reviewTimeout = 20 * time.Second

	// reviewReserve is the part of a page's time that they leave for the access check
	// after them, because the page shows nothing without it.
	reviewReserve = 5 * time.Second
)

// DiffRequest names what ReadChanges, ReadFilePatch or ReadReview reads. All of
// it comes from the visitor's request.
type DiffRequest struct {
	Org, Repo string

	// ID is that of the pull request, and Version that of one of its versions,
	// which need not be the current one.
	ID, Version string

	// Path and OldPath select one changed file by the raw bytes of PathRaw and
	// OldPathRaw in the comparison. OldPath is "" unless the file was renamed.
	// Only ReadFilePatch uses them.
	Path, OldPath string

	// Commit is the full ID of one commit of the version, or "" for all of them.
	// Only ReadReview uses it.
	Commit string
}

// Review is the comparison of a version's recorded commits with a patch, which
// is that of the version or of one commit in it. Changes is nil and Patch is
// empty if they can't be read, and Err says why.
type Review struct {
	Changes *storageapiv1.Comparison // with signature results
	Patch   []byte
	Err     error
}

// ReadReview returns the changes in a version for the web UI. The patch of a
// commit is the one from its first parent, and is empty if it has no parent.
//
// An error means that the visitor may not see the version, that the commit isn't
// among those that the comparison lists, which is a refusal with status 409, or
// that access couldn't be checked. Any other failure is in Err, so that it
// doesn't cost the visitor the rest of the page. Otherwise both kinds of error
// are as for ReadChanges.
func ReadReview(ctx context.Context, db *sql.DB, storage *client.Client, r DiffRequest) (Review, error) {
	c := call{client: storage, org: r.Org, repo: r.Repo}
	pr, err := c.version(ctx, db, r.ID, r.Version)
	if err != nil {
		return Review{}, err
	}
	diffCtx, cancel := withReserve(ctx, reviewTimeout, reviewReserve)
	defer cancel()
	var v Review
	v.Changes, v.Err = c.changes(diffCtx, pr.Version, c.client.CompareSigned)
	found := true
	switch {
	case v.Err != nil:
	case r.Commit == "":
		v.Patch, v.Err = c.patch(diffCtx, pr.Version)
	default:
		i := slices.IndexFunc(v.Changes.Commits, func(commit storageapiv1.Commit) bool { return commit.Oid == r.Commit })
		found = i >= 0
		if found && len(v.Changes.Commits[i].Parents) > 0 {
			v.Patch, v.Err = c.client.ComparePatch(diffCtx, c.org, c.repo, v.Changes.Commits[i].Parents[0], r.Commit)
			v.Err = diffError(v.Err)
		}
	}
	if err := c.checkRead(ctx, pr.RepositoryID); err != nil {
		return Review{}, err
	}
	if !found {
		return Review{}, &refusal{http.StatusConflict, "the version has no such commit"}
	}
	return v, nil
}

// ReadChanges returns the comparison of a version's recorded commits for the
// web UI, as the API's diff route does. storage acts as the signed-in visitor,
// and errors are as for ReadPull. A comparison that storage can't make, or that
// is too large, is a refusal with status 422.
func ReadChanges(ctx context.Context, db *sql.DB, storage *client.Client, r DiffRequest) (*storageapiv1.Comparison, error) {
	c := call{client: storage, org: r.Org, repo: r.Repo}
	pr, err := c.version(ctx, db, r.ID, r.Version)
	if err != nil {
		return nil, err
	}
	cmp, err := c.changes(ctx, pr.Version, c.client.Compare)
	if err := c.recheck(ctx, pr.RepositoryID, err); err != nil {
		return nil, err
	}
	return cmp, nil
}

// ReadFilePatch returns the patch of one changed file of a version for the web
// UI, as the API's route for it does. Errors are as for ReadChanges, and paths
// that can't name a changed file are a 422 too.
func ReadFilePatch(ctx context.Context, db *sql.DB, storage *client.Client, r DiffRequest) ([]byte, error) {
	if err := checkPaths(r.Path, r.OldPath); err != nil {
		return nil, err
	}
	c := call{client: storage, org: r.Org, repo: r.Repo}
	pr, err := c.version(ctx, db, r.ID, r.Version)
	if err != nil {
		return nil, err
	}
	patch, err := c.filePatch(ctx, pr.Version, r.Path, r.OldPath)
	if err := c.recheck(ctx, pr.RepositoryID, err); err != nil {
		return nil, err
	}
	return patch, nil
}

// recheck is checkRead after a comparison that ended with diffErr, which it
// returns if the caller still has access. A 422 tells the caller about the
// version, as a success does, so it needs the check too.
func (c call) recheck(ctx context.Context, repositoryID string, diffErr error) error {
	ref, refused := errors.AsType[*refusal](diffErr)
	if diffErr != nil && (!refused || ref.status != http.StatusUnprocessableEntity) {
		return diffErr
	}
	if err := c.checkRead(ctx, repositoryID); err != nil {
		return err
	}
	return diffErr
}

func (h *handler) getFilePatch(r *http.Request, c call) (int, any, error) {
	path, oldPath, err := readFileQuery(r.URL.RawQuery)
	if err != nil {
		return 0, nil, err
	}
	ctx := r.Context()
	pr, err := c.version(ctx, h.db, r.PathValue("id"), r.PathValue("version"))
	if err != nil {
		return 0, nil, err
	}
	patch, err := c.filePatch(ctx, pr.Version, path, oldPath)
	return c.answerDiff(ctx, pr, patch, err)
}

// answerDiff returns the response to a request for a diff of pr.Version, which
// ended with diffErr, after it has checked the caller's access again.
//
// The headers of a success name the branches and commits, which a reviewer
// repeats in an approval. A branch name need not be UTF-8, so it is in base64, as
// in the approval request of the Storage API.
func (c call) answerDiff(ctx context.Context, pr PullRequest, diff any, diffErr error) (int, any, error) {
	if err := c.recheck(ctx, pr.RepositoryID, diffErr); err != nil {
		return 0, nil, err
	}
	v := pr.Version
	c.header.Set("Margit-Source-Ref-Raw", base64.StdEncoding.EncodeToString([]byte(v.SourceRef)))
	c.header.Set("Margit-Target-Ref-Raw", base64.StdEncoding.EncodeToString([]byte(v.TargetRef)))
	c.header.Set("Margit-Source-Oid", v.SourceOID)
	c.header.Set("Margit-Target-Oid", v.TargetOID)
	c.header.Set("Margit-Merge-Base", v.MergeBaseOID)
	return http.StatusOK, diff, nil
}

// readFileQuery reads the query of the route for one file's patch. oldPath is ""
// if the query has none.
func readFileQuery(query string) (path, oldPath string, err error) {
	q, err := url.ParseQuery(query)
	if err != nil {
		return "", "", &refusal{http.StatusBadRequest, "malformed query string"}
	}
	if len(q["path"]) != 1 {
		return "", "", &refusal{http.StatusUnprocessableEntity, "exactly one path is required"}
	}
	if old := q["old_path"]; len(old) > 1 || len(old) == 1 && old[0] == "" {
		return "", "", &refusal{http.StatusUnprocessableEntity, "old_path must have one value that isn't empty, or be left out"}
	}
	path, oldPath = q.Get("path"), q.Get("old_path")
	return path, oldPath, checkPaths(path, oldPath)
}

// maxPathBytes bounds each path of a request for one file's patch.
const maxPathBytes = 4096

// checkPaths refuses paths that can't name a changed file. oldPath is "" for a
// file that wasn't renamed.
func checkPaths(path, oldPath string) error {
	if len(path) > maxPathBytes || len(oldPath) > maxPathBytes {
		return &refusal{http.StatusUnprocessableEntity, "a path must be at most 4096 bytes"}
	}
	if !cleanPath(path) || oldPath != "" && !cleanPath(oldPath) {
		return &refusal{http.StatusUnprocessableEntity, "a path must be relative and clean, without empty, . or .. names or NUL"}
	}
	if path == oldPath {
		return &refusal{http.StatusUnprocessableEntity, "old_path must differ from path"}
	}
	return nil
}

func cleanPath(p string) bool {
	for name := range strings.SplitSeq(p, "/") {
		if name == "" || name == "." || name == ".." || strings.Contains(name, "\x00") {
			return false
		}
	}
	return true
}

// version returns a pull request with one of its versions in place of the
// current one, after the first access check.
func (c call) version(ctx context.Context, db *sql.DB, id, version string) (PullRequest, error) {
	_, repo, err := c.access(ctx)
	if err != nil {
		return PullRequest{}, err
	}
	if !ulid.MatchString(id) || !ulid.MatchString(version) {
		return PullRequest{}, databaseError(ErrNotFound)
	}
	pr, err := GetVersion(ctx, db, repo.Id, id, version)
	return pr, databaseError(err)
}

// compareFunc is client.Client.Compare or CompareSigned.
type compareFunc func(ctx context.Context, org, repo, base, head string) (*storageapiv1.Comparison, error)

// changes compares the recorded commits of v.
func (c call) changes(ctx context.Context, v Version, compare compareFunc) (*storageapiv1.Comparison, error) {
	// Compare refuses an answer about other commits than these two.
	cmp, err := compare(ctx, c.org, c.repo, v.TargetOID, v.SourceOID)
	if err != nil {
		return nil, diffError(err)
	}
	if cmp.MergeBase != v.MergeBaseOID {
		return nil, errors.New("pulls: storage compared a version from another merge base than the recorded one")
	}
	return cmp, nil
}

// patch returns the patch of v.
//
// Two tips can have several merge bases. The recorded one is an ancestor of the
// source, so as base it leaves storage no choice. If the record is wrong, storage can
// make the patch from other commits, and the client then refuses it.
func (c call) patch(ctx context.Context, v Version) ([]byte, error) {
	patch, err := c.client.ComparePatchBetween(ctx, c.org, c.repo, v.MergeBaseOID, v.SourceOID)
	return patch, diffError(err)
}

// filePatch is patch for one changed file. checkPaths has accepted the paths.
func (c call) filePatch(ctx context.Context, v Version, path, oldPath string) ([]byte, error) {
	patch, err := c.client.CompareFilePatchBetween(ctx, c.org, c.repo, client.FilePatchQuery{
		Base: v.MergeBaseOID, Head: v.SourceOID, Path: path, OldPath: oldPath,
	})
	if status(err) == http.StatusNotFound {
		// Storage doesn't say which of the two is missing.
		return nil, &refusal{http.StatusUnprocessableEntity, "storage has no such changed file in this version, or doesn't have its commits"}
	}
	return patch, diffError(err)
}
