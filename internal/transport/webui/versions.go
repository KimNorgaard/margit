package webui

import (
	"context"
	"net/http"
	"net/url"
	"time"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

// versionParam is the query parameter that marks a version in the list of versions.
const versionParam = "version"

// PullVersion is a recorded version of a pull request. It doesn't say who made it,
// as in the API.
type PullVersion struct {
	ID        string
	CreatedAt time.Time

	// SourceRef and TargetRef are as in PullRequest.
	SourceRef, TargetRef string

	SourceOID, TargetOID, MergeBaseOID string
}

// VersionPage is a page of the versions of a pull request, newest first. CurrentID
// is the ID of the current version, which can be on another page, and Next is "" on
// the last one.
type VersionPage struct {
	Versions  []PullVersion
	CurrentID string
	Next      string
}

// VersionDetails is a pull request with one of its versions and the comments on that
// version.
type VersionDetails struct {
	PullRequest

	Version  PullVersion
	Current  bool
	Comments []PullComment
}

// versionList is the list of a pull request's versions. Pull is the URL of the pull
// request, and Selected the ID of the version that the visitor came from, or "".
type versionList struct {
	Pull, Selected string
	Rows           []versionRow
}

// versionRow is a version. URL is its page, or for the current version in a list
// that of the pull request.
type versionRow struct {
	ID, URL, Date              string
	Source, Target             branch
	SourceCommit, TargetCommit string
	Current, Selected          bool
}

// versions lists the versions of a pull request.
func (h *handler) versions(ctx context.Context, r *http.Request) (*view, error) {
	cursor, err := h.pullCursor(r)
	if err != nil {
		return nil, err
	}
	selected := r.URL.Query().Get(versionParam)
	if q := r.URL.Query()[versionParam]; len(q) > 1 || len(q) == 1 && !sessionID.MatchString(selected) {
		return nil, errNotFound
	}
	repo, id := &storageapiv1.Repository{Org: r.PathValue("org"), Name: r.PathValue("repo")}, r.PathValue("id")
	got, err := h.auth.ListVersions(ctx, h.client, repo.Org, repo.Name, id, cursor)
	if statusCode(err) == http.StatusConflict {
		return nil, errStalePage
	}
	if err != nil {
		return nil, pullError(err)
	}
	v := &view{Template: "versions", Title: "Versions · " + repo.Org + "/" + repo.Name, Org: repo.Org, Repo: repo.Name}
	v.page(versionsURL(repo, id, selected), cursor, got.Next)
	v.Versions = &versionList{Pull: pullURL(repo, id), Selected: selected, Rows: make([]versionRow, len(got.Versions))}
	for i, version := range got.Versions {
		row := v.versionRow(repo, id, version)
		row.Selected = version.ID == selected
		if version.ID == got.CurrentID {
			row.Current, row.URL = true, v.Versions.Pull
		}
		v.Versions.Rows[i] = row
	}
	return v, nil
}

// version shows one recorded version of a pull request with the comments on it. The
// page never has a form, also if the version is the current one, because a refresh
// can replace it at any time.
func (h *handler) version(ctx context.Context, r *http.Request) (*view, error) {
	cursor, err := h.pullCursor(r)
	if err != nil {
		return nil, err
	}
	if selected := r.URL.Query()["commit"]; len(selected) > 1 || len(selected) == 1 && !objectID.MatchString(selected[0]) {
		return nil, errNotFound
	}
	repo, id := &storageapiv1.Repository{Org: r.PathValue("org"), Name: r.PathValue("repo")}, r.PathValue("id")
	got, next, err := h.auth.ReadVersion(ctx, h.client, repo.Org, repo.Name, id, r.PathValue("version"), cursor)
	if err != nil {
		return nil, pullError(err)
	}
	v := &view{Template: "pull", Org: repo.Org, Repo: repo.Name}
	v.page(viewURL(r, cursorParam, ""), cursor, next)
	commit := func(oid string) crumb { return crumb{Name: short(oid), URL: commitURL(repo, oid)} }
	row := v.versionRow(repo, id, got.Version)
	row.Current = got.Current
	v.Pull = &pullDetails{
		pullRow:      v.pullRow(repo, got.PullRequest),
		SourceCommit: commit(got.Version.SourceOID),
		TargetCommit: commit(got.Version.TargetOID),
		MergeBase:    commit(got.Version.MergeBaseOID),
		Versions:     versionsURL(repo, id, got.Version.ID),
		Version:      &row,
	}
	v.comments(got.Comments)
	if h.auth.ReadReview != nil {
		shown := &PullDetails{PullRequest: got.PullRequest, VersionID: got.Version.ID, SourceOID: got.Version.SourceOID}
		if err := h.review(ctx, r, v, shown); err != nil {
			return nil, err
		}
	}
	v.Title = v.Pull.Title + " · version " + got.Version.ID + " · " + repo.Org + "/" + repo.Name
	return v, nil
}

func (v *view) versionRow(repo *storageapiv1.Repository, id string, version PullVersion) versionRow {
	return versionRow{
		ID:           version.ID,
		URL:          versionURL(repo, id, version.ID),
		Date:         date(version.CreatedAt.Unix(), ""),
		Source:       v.branch(version.SourceRef),
		Target:       v.branch(version.TargetRef),
		SourceCommit: short(version.SourceOID),
		TargetCommit: short(version.TargetOID),
	}
}

// versionsURL returns the list of a pull request's versions, which marks the version
// selected unless that is "".
func versionsURL(repo *storageapiv1.Repository, id, selected string) string {
	u := pullURL(repo, id) + "/versions"
	if selected != "" {
		u += "?" + url.Values{versionParam: {selected}}.Encode()
	}
	return u
}

// versionURL returns the page of one version of a pull request.
func versionURL(repo *storageapiv1.Repository, id, version string) string {
	return pullURL(repo, id) + "/versions/" + url.PathEscape(version)
}
