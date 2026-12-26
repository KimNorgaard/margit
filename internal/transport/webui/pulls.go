package webui

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"

	storageapiv1 "github.com/KimNorgaard/margit/pkg/api/storageapi/v1"
)

var (
	errPulls = errors.New("webui: pull requests unavailable")

	// errStalePage means that the pull request was refreshed while the page was
	// read, or since the page that its cursor comes from.
	errStalePage = errors.New("webui: pull request refreshed")
)

// PullRequest is what the list shows of a pull request. It has no field for a
// person, because reading a repository gives no right to an account ID or a
// subject (Spec 14 section 6.3).
type PullRequest struct {
	ID, Title string
	Closed    bool
	CreatedAt time.Time

	// SourceRef and TargetRef are the full names in the current version, and
	// need not be UTF-8.
	SourceRef, TargetRef string
}

// PullDetails is a pull request with the commits of its current version and
// comments on that version.
type PullDetails struct {
	PullRequest

	// VersionID is the ID of the current version.
	VersionID string

	SourceOID, TargetOID, MergeBaseOID string

	// Outdated means that a branch has left the recorded commits.
	Outdated bool

	Comments []PullComment
}

// PullComment is a comment. It doesn't say who wrote it, as in the API.
type PullComment struct {
	ID        string
	ParentID  string // the comment on the same version that this one replies to, or ""
	Body      string
	CreatedAt time.Time
}

// pullRow is a pull request in a list.
type pullRow struct {
	Title, URL, State, Date string
	Source, Target          branch
}

// branch is the name of a branch or a changed file. Quoted is as in refRow.
type branch struct{ Name, Quoted string }

// pullDetails is the pull request of a pull request page.
type pullDetails struct {
	pullRow
	SourceCommit, TargetCommit, MergeBase crumb
	Outdated                              bool

	// Changes is the URL of the current version's changes, and empty when those
	// pages are off.
	Changes string

	// Reviewers is the URL of the reviewers page, and empty unless the visitor can
	// write.
	Reviewers string

	Comments []commentRow
}

type commentRow struct {
	ID, Text, Date string

	// Parent is the comment that this one replies to. Its name is empty if there is
	// none, and its URL if the parent isn't on this page.
	Parent crumb

	// Reply is nil if the visitor can't comment.
	Reply *pullFormView
}

func (h *handler) pulls(ctx context.Context, r *http.Request) (*view, error) {
	cursor, err := h.pullCursor(r)
	if err != nil {
		return nil, err
	}
	org, name := r.PathValue("org"), r.PathValue("repo")
	prs, next, err := h.auth.ListPulls(ctx, h.client, org, name, cursor)
	if err != nil {
		return nil, pullError(err)
	}
	repo := &storageapiv1.Repository{Org: org, Name: name}
	v := &view{Template: "pulls", Title: "Pull requests · " + org + "/" + name, Org: org, Repo: name}
	v.page(pullURL(repo, ""), cursor, next)
	if h.auth.ListReviewer != nil {
		v.Listing = listingURL(repo)
	}
	v.Pulls = make([]pullRow, len(prs))
	for i, pr := range prs {
		v.Pulls[i] = v.pullRow(repo, pr)
	}
	return v, nil
}

func (h *handler) pull(ctx context.Context, r *http.Request) (*view, error) {
	cursor, err := h.pullCursor(r)
	if err != nil {
		return nil, err
	}
	org, name := r.PathValue("org"), r.PathValue("repo")
	pr, next, err := h.auth.ReadPull(ctx, h.client, org, name, r.PathValue("id"), cursor)
	if statusCode(err) == http.StatusConflict {
		return nil, errStalePage
	}
	if err != nil {
		return nil, pullError(err)
	}
	repo := &storageapiv1.Repository{Org: org, Name: name}
	v := &view{Template: "pull", Org: org, Repo: name}
	v.page(pullURL(repo, pr.ID), cursor, next)
	commit := func(oid string) crumb { return crumb{Name: short(oid), URL: commitURL(repo, oid)} }
	v.Pull = &pullDetails{
		pullRow:      v.pullRow(repo, pr.PullRequest),
		SourceCommit: commit(pr.SourceOID),
		TargetCommit: commit(pr.TargetOID),
		MergeBase:    commit(pr.MergeBaseOID),
		Outdated:     pr.Outdated,
		Comments:     make([]commentRow, len(pr.Comments)),
	}
	for i, c := range pr.Comments {
		row := commentRow{ID: c.ID, Text: v.plain(c.Body), Date: date(c.CreatedAt.Unix(), ""), Parent: crumb{Name: c.ParentID}}

		// The parent can be on another page, or come after its reply.
		if c.ParentID != "" && slices.ContainsFunc(pr.Comments, func(p PullComment) bool { return p.ID == c.ParentID }) {
			row.Parent.URL = "#comment-" + c.ParentID
		}
		v.Pull.Comments[i] = row
	}
	if h.auth.ReadChanges != nil {
		v.Pull.Changes = changesURL(repo, pr.ID, pr.VersionID)
	}
	if h.auth.AddComment != nil {
		if err := h.offerForms(ctx, r, v, pr); err != nil {
			return nil, err
		}
	}
	v.Title = v.Pull.Title + " · " + org + "/" + name
	return v, nil
}

// pullCursor returns the cursor of a pull request page. It refuses an anonymous
// visitor before anything is read, so the answer says nothing about the
// repository. A repeated cursor is refused, because the page could otherwise be
// another one than the URL asks for.
func (h *handler) pullCursor(r *http.Request) (string, error) {
	if !h.signedIn {
		return "", errSignIn
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(q["cursor"]) > 1 {
		return "", errNotFound
	}
	return q.Get("cursor"), nil
}

// pullError marks an error without a status as an outage.
func pullError(err error) error {
	if statusCode(err) != 0 {
		return err
	}
	return fmt.Errorf("%w: %w", errPulls, err)
}

// page sets the links to the first and the next page of the list at first, which
// can have a query.
func (v *view) page(first, cursor, next string) {
	if cursor != "" {
		v.First = first
	}
	if next != "" {
		sep := "?"
		if strings.Contains(first, "?") {
			sep = "&"
		}
		v.Next = first + sep + "cursor=" + url.QueryEscape(next)
	}
}

func (v *view) pullRow(repo *storageapiv1.Repository, pr PullRequest) pullRow {
	row := pullRow{
		Title:  v.plain(pr.Title),
		URL:    pullURL(repo, pr.ID),
		State:  "Open",
		Date:   date(pr.CreatedAt.Unix(), ""),
		Source: v.branch(pr.SourceRef),
		Target: v.branch(pr.TargetRef),
	}
	if !visible(row.Title) {
		row.Title = "(no visible title)"
	}
	if pr.Closed {
		row.State = "Closed"
	}
	return row
}

func (v *view) branch(ref string) branch {
	name := strings.TrimPrefix(ref, "refs/heads/")
	return branch{Name: v.plain(display(name)), Quoted: quotedRef(name)}
}

// visible reports whether s has something to see, which the text of a link
// needs.
func visible(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool {
		return unicode.IsGraphic(r) && !unicode.IsSpace(r) && !ignorable(r)
	})
}

// pullURL returns the page of a pull request, or of the list if id is "".
func pullURL(repo *storageapiv1.Repository, id string) string {
	u := url.URL{Path: "/" + repo.Org + "/" + repo.Name + "/pulls"}
	if id != "" {
		u.Path += "/" + id
	}
	return u.String()
}
