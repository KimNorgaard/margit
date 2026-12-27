package webui

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

const (
	// maxAutoLines and maxAutoPatch bound the patch that the summary shows by
	// itself, which it does only for a change of one file.
	maxAutoLines = 500
	maxAutoPatch = 100 << 10

	// maxFilePath is the Storage API's limit in bytes for each raw path of a file
	// patch request.
	maxFilePath = 4096
)

// errNoChanges means that the recorded commits of a version can't be compared.
var errNoChanges = errors.New("webui: recorded commits can't be compared")

// generated matches the names, without directories, of lock files and generated
// files. It knows only common names and doesn't read .gitattributes.
var generated = regexp.MustCompile(`^(?:go\.sum|go\.work\.sum|package-lock\.json|npm-shrinkwrap\.json|pnpm-lock\.yaml)$` +
	`|\.(?:lock|lockb|lockfile|pb\.go|gen\.go|min\.js|min\.css|js\.map|css\.map)$|_generated\.go$`)

// DiffRequest names a recorded version of a pull request and, for
// Auth.ReadFilePatch and Auth.ReadReview, a file or commit in it. All of it comes from the visitor's
// request.
type DiffRequest struct {
	Org, Repo, ID, Version string

	// Path and OldPath are raw bytes. OldPath is the path before a rename, and
	// empty for any other change.
	Path, OldPath string

	// Commit is the full ID of one commit of the version, or "" for all of them.
	// Only Auth.ReadReview uses it.
	Commit string
}

// Review is the changes of a pull request page. Patch is that of the version,
// or of one commit from its first parent, and empty if that commit has none.
// Changes is nil and Patch is empty if they can't be read, and Err says why.
type Review struct {
	Changes *Comparison
	Patch   []byte
	Err     error
}

// changes is the version of a changes page. File is set on the page of one
// file, which has only the fields up to it.
type changes struct {
	Version, URL, Discussion string
	VersionPage              string // with the comments on the version, or ""
	File                     *fileRow

	Source, Target, MergeBase crumb
	Command                   string
	Commits                   int64
	Additions, Deletions      int64
	Files                     []fileRow
}

// fileRow is a changed file. Old is the name before a rename, or nil. URL is
// empty for a binary file and for a path too long for a link.
type fileRow struct {
	Name                 branch
	Old                  *branch
	Status, URL          string
	Additions, Deletions int64
	Binary, Generated    bool
}

// changes shows the summary of a version's changes, or the patch of the file
// that the query names. Neither reads what the other shows, except that the
// summary has the patch of a small change of one file.
func (h *handler) changes(ctx context.Context, r *http.Request) (*view, error) {
	req, err := h.diffRequest(r)
	if err != nil {
		return nil, err
	}
	repo := &storageapiv1.Repository{Org: req.Org, Name: req.Repo}
	c := &changes{
		Version:    req.Version,
		URL:        changesURL(repo, req.ID, req.Version),
		Discussion: pullURL(repo, req.ID),
	}
	if h.auth.ReadVersion != nil {
		c.VersionPage = versionURL(repo, req.ID, req.Version)
	}
	v := &view{Template: "changes", Title: "Changes · " + req.Org + "/" + req.Repo, Org: req.Org, Repo: req.Repo, Changes: c, DiffOptions: readDiffOptions(r)}
	if req.Path != "" {
		return v, h.filePatch(ctx, v, req)
	}

	cmp, err := h.auth.ReadChanges(ctx, h.client, req)
	if statusCode(err) == http.StatusUnprocessableEntity {
		return nil, errNoChanges
	}
	if err != nil {
		return nil, pullError(err)
	}
	commit := func(oid string) crumb { return crumb{Name: short(oid), URL: commitURL(repo, oid)} }
	c.Source, c.Target, c.MergeBase = commit(cmp.HeadOid), commit(cmp.BaseOid), commit(cmp.MergeBase)
	c.Command = "git diff " + cmp.MergeBase + " " + cmp.HeadOid
	c.Commits = cmp.AheadBy
	v.fileRows(cmp)
	if v.Truncated || len(c.Files) != 1 {
		return v, nil
	}
	f := c.Files[0]
	if f.URL == "" || f.Generated || f.Additions > maxAutoLines || f.Deletions > maxAutoLines-f.Additions {
		return v, nil
	}
	req.Path, req.OldPath = string(cmp.Files[0].PathRaw), oldPath(cmp.Files[0])
	patch, err := h.auth.ReadFilePatch(ctx, h.client, req)
	switch {
	case statusCode(err) == http.StatusUnprocessableEntity, err == nil && len(patch) > maxAutoPatch:
		v.Message = "This file's diff isn't shown here, because it is larger than " + size(maxAutoPatch) + " or can't be read. Open the file above to try it on its own page."
	case err != nil:
		return nil, pullError(err)
	default:
		v.setPatch(patch, noFileChange)
	}
	return v, nil
}

const noFileChange = "Git shows no change of this file."

// filePatch adds the patch of one file to v.
func (h *handler) filePatch(ctx context.Context, v *view, req DiffRequest) error {
	f := &fileRow{Name: v.fileName(req.Path)}
	if req.OldPath != "" {
		old := v.fileName(req.OldPath)
		f.Old = &old
	}
	v.Changes.File = f
	v.Title = f.Name.Name + " · " + v.Title
	patch, err := h.auth.ReadFilePatch(ctx, h.client, req)
	if statusCode(err) == http.StatusUnprocessableEntity {
		v.Message = "This diff is larger than 1 MiB or can't be read, so it isn't shown. Use the git command on the page of all changes to read it."
		return nil
	}
	if err != nil {
		return pullError(err)
	}
	v.setPatch(patch, noFileChange)
	return nil
}

// diffRequest reads the URL of a changes page. It refuses an anonymous visitor
// before anything is read, as pullCursor does, and a query that could mean
// another page than the URL asks for.
func (h *handler) diffRequest(r *http.Request) (DiffRequest, error) {
	if !h.signedIn {
		return DiffRequest{}, errSignIn
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return DiffRequest{}, errNotFound
	}
	for _, key := range fileParams {
		if len(q[key]) > 1 || q.Has(key) && q.Get(key) == "" {
			return DiffRequest{}, errNotFound
		}
	}
	if q.Has("old_path") && !q.Has("path") {
		return DiffRequest{}, errNotFound
	}
	path, old := q.Get("path"), q.Get("old_path")
	if path != "" && (!validPath(path) || old != "" && !validPath(old) || path == old) {
		return DiffRequest{}, errNotFound
	}
	return DiffRequest{
		Org: r.PathValue("org"), Repo: r.PathValue("repo"), ID: r.PathValue("id"), Version: r.PathValue("version"),
		Path: path, OldPath: old,
	}, nil
}

// validPath reports whether raw can name a changed file. The Forge API refuses
// other paths with the same status as a patch that can't be shown, and does so
// before it checks access.
func validPath(raw string) bool {
	// fs.ValidPath takes only UTF-8, and display changes no slash, dot or NUL.
	return len(raw) <= maxFilePath && raw != "." && !strings.Contains(raw, "\x00") && fs.ValidPath(display(raw))
}

// fileRows adds the files of cmp and their totals to v, and sets Truncated if
// some are missing.
func (v *view) fileRows(cmp *storageapiv1.Comparison) {
	c := v.Changes
	v.Truncated = cmp.Truncated
	remaining := 1 << 20 // Combined bytes of names and links, before HTML escaping.
	for _, f := range cmp.Files {
		// A name with its quoted form is never shorter than the raw path, so
		// this drops no row that would fit.
		if len(f.PathRaw)+len(f.OldPathRaw) > remaining {
			v.Truncated = true
			return
		}
		path, old := string(f.PathRaw), oldPath(f)
		row := fileRow{
			Name:      v.fileName(path),
			Status:    fileStatus(f.Status),
			Additions: f.Additions,
			Deletions: f.Deletions,
			Binary:    f.Additions < 0 || f.Deletions < 0,
			Generated: isGenerated(path) || isGenerated(old),
		}
		if old != "" {
			name := v.fileName(old)
			row.Old = &name
			remaining -= len(name.Name) + len(name.Quoted)
		}
		if !row.Binary && len(path) <= maxFilePath && len(old) <= maxFilePath {
			q := url.Values{"path": {path}}
			if old != "" {
				q.Set("old_path", old)
			}
			if u := c.URL + "?" + q.Encode(); len(u) <= maxURI {
				row.URL = u
			}
		}
		remaining -= len(row.Name.Name) + len(row.Name.Quoted) + len(row.URL)
		if remaining < 0 {
			v.Truncated = true
			return
		}
		if !row.Binary {
			c.Additions += f.Additions
			c.Deletions += f.Deletions
		}
		c.Files = append(c.Files, row)
	}
}

func isGenerated(path string) bool {
	return generated.MatchString(path[strings.LastIndexByte(path, '/')+1:])
}

// oldPath returns the raw path before a rename, and "" for any other change.
func oldPath(f storageapiv1.FileChange) string {
	if f.Status != storageapiv1.Renamed {
		return ""
	}
	return string(f.OldPathRaw)
}

func fileStatus(s storageapiv1.FileChangeStatus) string {
	switch s {
	case storageapiv1.Added:
		return "Added"
	case storageapiv1.Deleted:
		return "Deleted"
	case storageapiv1.Modified:
		return "Modified"
	case storageapiv1.Renamed:
		return "Renamed"
	case storageapiv1.TypeChanged:
		return "Type changed"
	}
	return "Changed"
}

// fileName returns the name to show for a raw path. Unlike a ref, a path can
// hold spaces, so it is also quoted where they are easy to miss.
func (v *view) fileName(raw string) branch {
	b := branch{Name: v.plain(display(raw)), Quoted: quotedRef(raw)}

	// quotedRef has already quoted a name with any other white space.
	if b.Quoted == "" && (strings.HasPrefix(raw, " ") || strings.HasSuffix(raw, " ") || strings.Contains(raw, "  ")) {
		b.Quoted = strconv.Quote(raw)
	}
	return b
}

// changesURL returns the page of the changes in one version of a pull request.
func changesURL(repo *storageapiv1.Repository, id, version string) string {
	return versionURL(repo, id, version) + "/changes"
}
